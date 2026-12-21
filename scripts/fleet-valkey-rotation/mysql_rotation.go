package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"maps"
	"time"
	"unicode/utf8"
)

const (
	mysqlPasswordKey        = "mysql-password"
	mysqlGenerationKey      = "mysql-generation"
	mysqlPhaseKey           = "mysql-rotation-phase"
	mysqlOtherPasswordKey   = "mysql-rotation-other-password"
	mysqlOtherGenerationKey = "mysql-rotation-other-generation"
	mysqlCompletedAtKey     = "mysql-rotation-completed-at"

	mysqlWaiting          rotationResult = "waiting for Fleet and MySQL"
	mysqlRetirementStaged rotationResult = "predecessor retirement staged"
)

type mysqlRotationSession interface {
	accepts(context.Context, string) (bool, error)
	retain(context.Context, string, string) error
	discard(context.Context) error
	close()
}

type mysqlRotator struct {
	store      credentialStore
	open       func(context.Context, string) (mysqlRotationSession, error)
	fleetReady func(context.Context, string) (bool, error)
	period     time.Duration
}

// MySQL owns its secondary password. Keep the intended successor in OpenBao
// before changing the database and record the retirement intent while both
// credentials still work. Fresh authentication resolves either lost response.
func (r mysqlRotator) reconcile(ctx context.Context, now time.Time) (rotationResult, error) {
	if r.period <= 0 {
		return "", errors.New("rotation period must be positive")
	}
	current, err := r.store.read(ctx)
	if err != nil {
		return "", err
	}
	phase, completed, err := validateMySQLRevision(current)
	if err != nil {
		return "", err
	}
	if completed.After(now) {
		return "", errors.New("stored Fleet MySQL rotation completion is in the future")
	}
	if phase == idle && !completed.IsZero() && now.Sub(completed) < r.period {
		return notDue, nil
	}

	active, other := current.values[mysqlPasswordKey], current.values[mysqlOtherPasswordKey]
	session, err := r.open(ctx, active)
	if err != nil {
		return "", err
	}
	defer session.close()

	// Serialize database work, and reread the KV version while we hold the
	// session lock. A worker that waited on the lock cannot replay an old phase.
	locked, err := r.store.read(ctx)
	if err != nil {
		return "", err
	}
	if locked.version != current.version || !maps.Equal(locked.values, current.values) {
		return mysqlWaiting, nil
	}
	generation := current.values[mysqlGenerationKey]
	if generation == "" {
		generation = "legacy"
	}
	ready, err := r.fleetReady(ctx, generation)
	if err != nil || !ready {
		return mysqlWaiting, err
	}

	next := credentialRevision{version: current.version, values: maps.Clone(current.values)}
	var result rotationResult
	switch phase {
	case idle:
		var password [32]byte
		var id [16]byte
		rand.Read(password[:])
		rand.Read(id[:])
		next.values[mysqlOtherPasswordKey] = hex.EncodeToString(password[:])
		next.values[mysqlOtherGenerationKey] = hex.EncodeToString(id[:])
		next.values[mysqlPhaseKey] = string(staged)
		result = successorStaged
	case staged:
		accepted, err := session.accepts(ctx, other)
		if err != nil {
			return "", err
		}
		if !accepted {
			if err := session.retain(ctx, active, other); err != nil {
				return "", err
			}
		}
		if err := requireMySQLAcceptance(ctx, session, other, true); err != nil {
			return "", err
		}
		if err := requireMySQLAcceptance(ctx, session, active, true); err != nil {
			return "", err
		}
		next.values[mysqlPasswordKey] = other
		next.values[mysqlGenerationKey] = current.values[mysqlOtherGenerationKey]
		next.values[mysqlOtherPasswordKey] = active
		next.values[mysqlOtherGenerationKey] = current.values[mysqlGenerationKey]
		next.values[mysqlPhaseKey] = string(promoted)
		result = successorPromoted
	case promoted:
		if err := requireMySQLAcceptance(ctx, session, other, true); err != nil {
			return "", err
		}
		next.values[mysqlPhaseKey] = string(retiring)
		result = mysqlRetirementStaged
	case retiring:
		accepted, err := session.accepts(ctx, other)
		if err != nil {
			return "", err
		}
		if accepted {
			ready, err := r.fleetReady(ctx, generation)
			if err != nil || !ready {
				return mysqlWaiting, err
			}
			if err := session.discard(ctx); err != nil {
				return "", err
			}
		}
		if err := requireMySQLAcceptance(ctx, session, other, false); err != nil {
			return "", err
		}
		if err := requireMySQLAcceptance(ctx, session, active, true); err != nil {
			return "", err
		}
		delete(next.values, mysqlOtherPasswordKey)
		delete(next.values, mysqlOtherGenerationKey)
		delete(next.values, mysqlPhaseKey)
		next.values[mysqlCompletedAtKey] = now.UTC().Format(time.RFC3339Nano)
		result = rotationCompleted
	}
	if _, _, err := validateMySQLRevision(next); err != nil {
		return "", err
	}
	if err := r.store.compareAndSet(ctx, next); err != nil {
		return "", err
	}
	return result, nil
}

func requireMySQLAcceptance(ctx context.Context, session mysqlRotationSession, password string, want bool) error {
	accepted, err := session.accepts(ctx, password)
	if err != nil {
		return err
	}
	if accepted != want {
		return errors.New("could not confirm the intended Fleet MySQL credential overlap")
	}
	return nil
}

func validateMySQLRevision(revision credentialRevision) (rotationPhase, time.Time, error) {
	values := revision.values
	phase := rotationPhase(values[mysqlPhaseKey])
	active, activeID := values[mysqlPasswordKey], values[mysqlGenerationKey]
	other, otherID := values[mysqlOtherPasswordKey], values[mysqlOtherGenerationKey]
	invalid := errors.New("stored Fleet MySQL credential state is incomplete or inconsistent")
	if revision.version <= 0 || !validPassword(active) || !utf8.ValidString(active) ||
		!validOptionalGeneration(activeID) || !validOptionalGeneration(otherID) {
		return "", time.Time{}, invalid
	}
	var completed time.Time
	if value := values[mysqlCompletedAtKey]; value != "" {
		var err error
		completed, err = time.Parse(time.RFC3339Nano, value)
		if err != nil || activeID == "" {
			return "", time.Time{}, invalid
		}
	}
	if phase == idle {
		if other != "" || otherID != "" {
			return "", time.Time{}, invalid
		}
		return phase, completed, nil
	}
	if !validPassword(other) || !utf8.ValidString(other) || active == other || activeID == otherID {
		return "", time.Time{}, invalid
	}
	if (phase == staged && otherID != "") || ((phase == promoted || phase == retiring) && activeID != "") {
		return phase, completed, nil
	}
	return "", time.Time{}, invalid
}
