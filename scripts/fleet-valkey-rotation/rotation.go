package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"strings"
	"time"
)

const (
	passwordKey        = "redis-password"
	generationKey      = "redis-generation"
	secondaryDigestKey = "redis-secondary-password-sha256"
	phaseKey           = "redis-rotation-phase"
	otherPasswordKey   = "redis-rotation-other-password"
	otherGenerationKey = "redis-rotation-other-generation"
	completedAtKey     = "redis-rotation-completed-at"
)

type rotationPhase string

const (
	idle     rotationPhase = ""
	staged   rotationPhase = "staged"
	promoted rotationPhase = "promoted"
	retiring rotationPhase = "retiring"
)

type credentialRevision struct {
	version int
	values  map[string]string
}

type credentialStore interface {
	read(context.Context) (credentialRevision, error)
	compareAndSet(context.Context, credentialRevision) error
}

type servingWorkloads interface {
	// cacheAuth checks both credentials against the same serving endpoints on
	// fresh connections. Only an explicit rejection returns false without an error.
	cacheAuth(ctx context.Context, active, overlap string) (activeAccepted, overlapAccepted bool, err error)
	fleetReady(ctx context.Context, generation string) (bool, error)
}

type rotator struct {
	store     credentialStore
	workloads servingWorkloads
	period    time.Duration
}

type rotationResult string

const (
	notDue             rotationResult = "not due"
	waiting            rotationResult = "waiting for Fleet and Valkey"
	successorStaged    rotationResult = "successor staged"
	successorPromoted  rotationResult = "successor promoted"
	predecessorRemoved rotationResult = "predecessor removal requested"
	rotationCompleted  rotationResult = "rotation verified"
)

// Reconcile commits at most one transition. Every credential required to
// resume is held in the same versioned entry as the phase and its ACL intent.
func (r rotator) reconcile(ctx context.Context, now time.Time) (rotationResult, error) {
	if r.period <= 0 {
		return "", errors.New("rotation period must be positive")
	}
	current, err := r.store.read(ctx)
	if err != nil {
		return "", err
	}
	phase, last, err := current.validate()
	if err != nil {
		return "", err
	}
	if last.After(now) {
		return "", errors.New("Fleet cache credential completion is in the future")
	}
	if phase == idle && !last.IsZero() && now.Sub(last) < r.period {
		return notDue, nil
	}

	active := current.values[passwordKey]
	other := current.values[otherPasswordKey]
	activeAccepted, overlapAccepted, err := r.workloads.cacheAuth(ctx, active, other)
	if err != nil || !activeAccepted || (phase != idle && overlapAccepted != (phase != retiring)) {
		return waiting, err
	}
	generation := current.values[generationKey]
	if generation == "" {
		generation = "legacy"
	}
	ready, err := r.workloads.fleetReady(ctx, generation)
	if err != nil || !ready {
		return waiting, err
	}

	next := credentialRevision{version: current.version, values: maps.Clone(current.values)}
	var result rotationResult
	switch phase {
	case idle:
		var password [32]byte
		var generation [16]byte
		rand.Read(password[:])
		rand.Read(generation[:])
		newPassword := hex.EncodeToString(password[:])
		next.values[otherPasswordKey] = newPassword
		next.values[otherGenerationKey] = hex.EncodeToString(generation[:])
		next.values[secondaryDigestKey] = passwordDigest(newPassword)
		next.values[phaseKey] = string(staged)
		result = successorStaged
	case staged:
		next.values[passwordKey] = other
		next.values[generationKey] = current.values[otherGenerationKey]
		next.values[otherPasswordKey] = active
		next.values[otherGenerationKey] = current.values[generationKey]
		next.values[secondaryDigestKey] = passwordDigest(active)
		next.values[phaseKey] = string(promoted)
		result = successorPromoted
	case promoted:
		delete(next.values, secondaryDigestKey)
		next.values[phaseKey] = string(retiring)
		result = predecessorRemoved
	case retiring:
		delete(next.values, otherPasswordKey)
		delete(next.values, otherGenerationKey)
		delete(next.values, phaseKey)
		next.values[completedAtKey] = now.UTC().Format(time.RFC3339Nano)
		result = rotationCompleted
	}
	if _, _, err := next.validate(); err != nil {
		return "", err
	}
	if err := r.store.compareAndSet(ctx, next); err != nil {
		return "", err
	}
	return result, nil
}

func (rev credentialRevision) validate() (rotationPhase, time.Time, error) {
	values := rev.values
	phase := rotationPhase(values[phaseKey])
	active, activeGen := values[passwordKey], values[generationKey]
	other, otherGen := values[otherPasswordKey], values[otherGenerationKey]
	digest := values[secondaryDigestKey]
	invalid := errors.New("Fleet cache credential state is incomplete or inconsistent")
	if rev.version <= 0 || !validPassword(active) || !validOptionalGeneration(activeGen) || !validOptionalGeneration(otherGen) {
		return "", time.Time{}, invalid
	}
	last := time.Time{}
	if value := values[completedAtKey]; value != "" {
		var err error
		last, err = time.Parse(time.RFC3339Nano, value)
		if err != nil || activeGen == "" {
			return "", time.Time{}, invalid
		}
	}
	if phase == idle {
		if other != "" || otherGen != "" || digest != "" {
			return "", time.Time{}, invalid
		}
		return phase, last, nil
	}
	if !validPassword(other) || active == other || activeGen == otherGen {
		return "", time.Time{}, invalid
	}
	switch phase {
	case staged:
		if otherGen != "" && digest == passwordDigest(other) {
			return phase, last, nil
		}
	case promoted:
		if activeGen != "" && digest == passwordDigest(other) {
			return phase, last, nil
		}
	case retiring:
		if activeGen != "" && digest == "" {
			return phase, last, nil
		}
	}
	return "", time.Time{}, invalid
}

func validPassword(value string) bool {
	return value != "" && !strings.ContainsRune(value, 0)
}

func validOptionalGeneration(value string) bool {
	return value == "" || (len(value) == 32 && strings.IndexFunc(value, func(r rune) bool {
		return !strings.ContainsRune("0123456789abcdef", r)
	}) < 0)
}

func passwordDigest(password string) string {
	digest := sha256.Sum256([]byte(password))
	return hex.EncodeToString(digest[:])
}
