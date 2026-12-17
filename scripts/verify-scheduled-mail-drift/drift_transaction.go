package main

import (
	"context"
	"errors"
	"time"
)

const driftCleanupTimeout = 6 * time.Second

type driftControl struct {
	load    func(context.Context) (string, error)
	create  func(context.Context) (string, error)
	remove  func(context.Context, string) error
	observe func(context.Context) error
}

func exerciseMailDrift(ctx context.Context, control driftControl) (result error) {
	if existing, err := control.load(ctx); err != nil || existing != "" {
		return errors.New("disposable registration absence was not verified before the exercise")
	}

	// Arm cleanup before the first write. A lost response can leave the marker
	// installed. Cleanup can find this run's randomly named registration even
	// when the server's create receipt is lost.
	var createdID string
	defer func() {
		// Actions signals the Bash entry process first and escalates after 7.5
		// seconds. Leave time for the wrapper to encrypt the restoration result.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), driftCleanupTimeout)
		defer cancel()
		if err := removeExerciseRegistration(cleanup, createdID, control); err != nil {
			result = errors.Join(result, err)
		}
	}()
	var err error
	createdID, err = control.create(ctx)
	if err != nil || createdID == "" {
		return errors.New("disposable registration creation was not verified")
	}
	if live, err := control.load(ctx); err != nil || live != createdID {
		return errors.New("live registration did not match the disposable registration")
	}
	if err := control.observe(ctx); err != nil {
		return errors.New("scheduled drift observation did not pass")
	}
	return nil
}

func removeExerciseRegistration(ctx context.Context, createdID string, control driftControl) error {
	const uncertain = "removal of the disposable registration is unverified"
	current, err := control.load(ctx)
	if err != nil {
		return errors.New(uncertain)
	}
	if current == "" {
		return nil
	}
	if createdID != "" && current != createdID {
		return errors.New(uncertain)
	}
	// A lost removal receipt is harmless if the subsequent read verifies absence.
	_ = control.remove(ctx, current)
	if live, err := control.load(ctx); err != nil || live != "" {
		return errors.New(uncertain)
	}
	return nil
}
