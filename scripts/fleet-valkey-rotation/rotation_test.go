package main

import (
	"context"
	"errors"
	"maps"
	"testing"
	"time"
)

func TestRetireOnlyAfterLiveHandoffAndResumeFromEachVersion(t *testing.T) {
	const oldPassword = "fixture-predecessor\n"
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	store := &fixtureStore{current: credentialRevision{version: 9, values: map[string]string{
		passwordKey: oldPassword, "preserve-me": "existing metadata",
	}}}
	workloads := &fixtureWorkloads{accepted: map[string]bool{oldPassword: true}, generation: "legacy"}

	reconcile := func(want rotationResult, writes int) {
		t.Helper()
		// A new job has only the restored OpenBao revision and fresh observations.
		r := rotator{store: store, workloads: workloads, period: 7 * 24 * time.Hour}
		got, err := r.reconcile(t.Context(), now)
		if got != want || err != nil || store.writes != writes {
			t.Fatalf("got outcome %q with %d writes and error %v, want %q with %d writes", got, store.writes, err, want, writes)
		}
	}
	workloads.generation = ""
	reconcile(waiting, 0)
	workloads.generation = "legacy"
	reconcile(successorStaged, 1)
	nextPassword := store.current.values[otherPasswordKey]
	nextGeneration := store.current.values[otherGenerationKey]
	if nextPassword == "" || nextPassword == oldPassword || len(nextGeneration) != 32 || store.current.values[passwordKey] != oldPassword || store.current.values[generationKey] != "" {
		t.Fatal("staging changed the active projection or omitted the successor")
	}
	reconcile(waiting, 1)
	workloads.accepted[nextPassword] = true
	reconcile(successorPromoted, 2)
	if store.current.values[passwordKey] != nextPassword || store.current.values[generationKey] != nextGeneration || store.current.values[otherPasswordKey] != oldPassword || store.current.values[phaseKey] != string(promoted) {
		t.Fatal("promotion did not preserve overlap and atomically change the active generation")
	}
	reconcile(waiting, 2)
	workloads.generation = nextGeneration
	reconcile(predecessorRemoved, 3)
	if store.current.values[phaseKey] != string(retiring) || store.current.values[otherPasswordKey] != oldPassword {
		t.Fatal("retirement must preserve enough private state to verify a genuine rejection")
	}
	reconcile(waiting, 3)
	workloads.accepted[oldPassword] = false
	reconcile(rotationCompleted, 4)
	if store.current.values[otherPasswordKey] != "" || store.current.values[phaseKey] != "" || store.current.values[completedAtKey] != now.Format(time.RFC3339Nano) || store.current.values["preserve-me"] != "existing metadata" {
		t.Fatal("completion did not clear retired material, preserve metadata, and record its cadence")
	}
	reconcile(notDue, 4)
	now = now.Add(7 * 24 * time.Hour)
	reconcile(successorStaged, 5)
}

func TestStopsWhenStateOrObservationIsUncertain(t *testing.T) {
	const active = "fixture-active"
	errProbe := errors.New("fixture cache transport failed")
	errWrite := errors.New("fixture version conflict")
	for _, test := range []struct {
		name       string
		values     map[string]string
		probeError error
		writeError error
		wantError  error
		attempts   int
	}{
		{name: "manually managed overlap", values: map[string]string{passwordKey: active, secondaryDigestKey: "fixture-existing-digest"}},
		{name: "malformed generation", values: map[string]string{passwordKey: active, generationKey: "malformed"}},
		{name: "unknown phase", values: map[string]string{passwordKey: active, phaseKey: "lost"}},
		{name: "unknown cache result", values: map[string]string{passwordKey: active}, probeError: errProbe, wantError: errProbe},
		{name: "CAS conflict", values: map[string]string{passwordKey: active}, writeError: errWrite, wantError: errWrite, attempts: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := &fixtureStore{current: credentialRevision{version: 8, values: maps.Clone(test.values)}, writeError: test.writeError}
			workloads := &fixtureWorkloads{accepted: map[string]bool{active: true}, generation: "legacy", probeError: test.probeError}
			r := rotator{store: store, workloads: workloads, period: time.Hour}
			_, err := r.reconcile(t.Context(), time.Now())
			if err == nil || (test.wantError != nil && !errors.Is(err, test.wantError)) || store.attempts != test.attempts || store.writes != 0 || !maps.Equal(store.current.values, test.values) {
				t.Fatalf("unexpected result with error %v, %d write attempts, and %d writes", err, store.attempts, store.writes)
			}
		})
	}
}

type fixtureStore struct {
	current    credentialRevision
	writeError error
	attempts   int
	writes     int
}

func (s *fixtureStore) read(context.Context) (credentialRevision, error) {
	return s.current, nil
}

func (s *fixtureStore) compareAndSet(_ context.Context, update credentialRevision) error {
	s.attempts++
	if update.version != s.current.version {
		return errors.New("expected current credential revision")
	}
	if s.writeError != nil {
		return s.writeError
	}
	s.current = credentialRevision{version: update.version + 1, values: update.values}
	s.writes++
	return nil
}

type fixtureWorkloads struct {
	accepted   map[string]bool
	generation string
	probeError error
}

func (w *fixtureWorkloads) cacheAuth(_ context.Context, active, overlap string) (bool, bool, error) {
	return w.accepted[active], w.accepted[overlap], w.probeError
}

func (w *fixtureWorkloads) fleetReady(_ context.Context, generation string) (bool, error) {
	return generation == w.generation, nil
}
