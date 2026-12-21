package main

import (
	"context"
	"errors"
	"maps"
	"testing"
	"time"
)

func TestMySQLHandoffResumesWithoutRepeatingDatabaseChanges(t *testing.T) {
	const old = "Fixture's whitespace \\ and trailing newline\n"
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	store := &fixtureStore{current: credentialRevision{version: 9, values: map[string]string{
		mysqlPasswordKey: old, "fixture-annotation": "keep",
	}}}
	db := &fixtureMySQL{primary: old}
	fleetGeneration := ""
	fleetReady := func(_ context.Context, generation string) (bool, error) {
		return generation == fleetGeneration, nil
	}
	reconcile := func(want rotationResult, writes int, wantErr error) {
		t.Helper()
		worker := mysqlRotator{store: store, open: db.open, fleetReady: fleetReady, period: 7 * 24 * time.Hour}
		got, err := worker.reconcile(t.Context(), now)
		if got != want || store.writes != writes || !errors.Is(err, wantErr) {
			t.Fatalf("got result %q, %d writes and error %v, want %q, %d writes and error %v", got, store.writes, err, want, writes, wantErr)
		}
		if db.locked {
			t.Fatal("the worker did not release its database session")
		}
	}

	reconcile(mysqlWaiting, 0, nil)
	fleetGeneration = "legacy"
	reconcile(successorStaged, 1, nil)
	successor, successorID := store.current.values[mysqlOtherPasswordKey], store.current.values[mysqlOtherGenerationKey]
	if db.retains != 0 || store.current.values[mysqlPasswordKey] != old || successor == old || len(successorID) != 32 {
		t.Fatal("staging must persist a distinct successor before changing MySQL")
	}

	lost := errors.New("fixture response was lost")
	db.retainError = lost
	reconcile("", 1, lost)
	db.retainError = nil
	if db.primary != successor || db.secondary != old || store.current.values[mysqlPasswordKey] != old {
		t.Fatal("lost response moved the serving projection or dropped the predecessor")
	}
	conflict := errors.New("fixture CAS conflict")
	store.writeError = conflict
	reconcile("", 1, conflict)
	store.writeError = nil
	reconcile(successorPromoted, 2, nil)
	if db.retains != 1 || store.current.values[mysqlPasswordKey] != successor ||
		store.current.values[mysqlGenerationKey] != successorID || store.current.values[mysqlOtherPasswordKey] != old {
		t.Fatal("the retry must confirm overlap without replaying the database mutation")
	}

	reconcile(mysqlWaiting, 2, nil)
	fleetGeneration = successorID
	reconcile(mysqlRetirementStaged, 3, nil)
	if db.discards != 0 || db.secondary != old {
		t.Fatal("the worker must persist retirement intent before discarding the predecessor")
	}
	fleetGeneration = "legacy"
	reconcile(mysqlWaiting, 3, nil)
	fleetGeneration = successorID
	originalReady := fleetReady
	calls := 0
	fleetReady = func(context.Context, string) (bool, error) {
		calls++
		return calls == 1, nil
	}
	reconcile(mysqlWaiting, 3, nil)
	fleetReady = originalReady
	if db.discards != 0 {
		t.Fatal("a stale Fleet acknowledgement must not retire the predecessor")
	}
	db.probeError = errors.New("fixture endpoint stopped responding")
	reconcile("", 3, db.probeError)
	db.probeError = nil
	db.discardError = lost
	reconcile("", 3, lost)
	db.discardError = nil
	reconcile(rotationCompleted, 4, nil)
	if db.discards != 1 || db.secondary != "" || db.primary != successor || store.current.values[mysqlOtherPasswordKey] != "" ||
		store.current.values[mysqlPhaseKey] != "" || store.current.values[mysqlCompletedAtKey] != now.Format(time.RFC3339Nano) ||
		store.current.values["fixture-annotation"] != "keep" {
		t.Fatal("the retry must confirm retirement, clear old material, and preserve the active credential")
	}
	reconcile(notDue, 4, nil)
}

func TestMySQLRotationDoesNotActOnARevisionReadBeforeTheLock(t *testing.T) {
	const active = "fixture predecessor"
	store := &fixtureStore{current: credentialRevision{version: 5, values: map[string]string{
		mysqlPasswordKey: active, mysqlOtherPasswordKey: "fixture successor",
		mysqlOtherGenerationKey: "22222222222222222222222222222222", mysqlPhaseKey: string(staged),
	}}}
	db := &fixtureMySQL{primary: active}
	for _, change := range []func(){
		func() { store.current.version++ },
		func() {
			store.current.values = maps.Clone(store.current.values)
			store.current.values[mysqlOtherPasswordKey] = "different restored candidate"
		},
	} {
		worker := mysqlRotator{
			store: store,
			open: func(ctx context.Context, password string) (mysqlRotationSession, error) {
				change()
				return db.open(ctx, password)
			},
			fleetReady: func(context.Context, string) (bool, error) {
				t.Fatal("a stale worker should not continue after it locks MySQL")
				return false, nil
			},
			period: time.Hour,
		}
		if got, err := worker.reconcile(t.Context(), time.Now()); got != mysqlWaiting || err != nil {
			t.Fatalf("expected the stale version to wait, got %q with error %v", got, err)
		}
		if db.retains != 0 || db.discards != 0 || store.attempts != 0 || db.locked {
			t.Fatal("a stale worker mutated state or kept its database lock")
		}
	}
}

type fixtureMySQL struct {
	primary, secondary                    string
	retains, discards                     int
	locked                                bool
	probeError, retainError, discardError error
}

func (db *fixtureMySQL) open(_ context.Context, password string) (mysqlRotationSession, error) {
	if db.locked || (password != db.primary && password != db.secondary) {
		return nil, errors.New("fixture could not acquire the database session")
	}
	db.locked = true
	return db, nil
}

func (db *fixtureMySQL) accepts(_ context.Context, password string) (bool, error) {
	return password == db.primary || password == db.secondary, db.probeError
}

func (db *fixtureMySQL) retain(_ context.Context, current, successor string) error {
	if !db.locked || db.primary != current {
		return errors.New("fixture refused a stale predecessor")
	}
	db.primary, db.secondary = successor, current
	db.retains++
	return db.retainError
}

func (db *fixtureMySQL) discard(context.Context) error {
	if !db.locked {
		return errors.New("fixture refused to discard without the database lock")
	}
	db.secondary = ""
	db.discards++
	return db.discardError
}

func (db *fixtureMySQL) close() { db.locked = false }
