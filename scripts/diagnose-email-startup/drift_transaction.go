package main

import (
	"context"
	"errors"
	"time"
)

type driftClient struct {
	id, description, fingerprint string
}

type driftControl struct {
	load           func(context.Context) (driftClient, error)
	setDescription func(context.Context, string, string) error
	observe        func(context.Context) error
}

func exerciseMailDrift(ctx context.Context, marker string, control driftControl) (result error) {
	baseline, err := control.load(ctx)
	if err != nil || baseline.id == "" || baseline.fingerprint == "" || baseline.description != "Webmail" || marker == baseline.description {
		return errors.New("webmail client does not match the exercise baseline")
	}

	// Arm cleanup before the first write. A lost response can leave the marker
	// installed, and a cancelled observation must still allow restoration.
	defer func() {
		// Actions signals the Bash entry process first and escalates after 7.5
		// seconds. Leave time for the wrapper to encrypt the restoration result.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 6*time.Second)
		defer cancel()
		if err := restoreMailDrift(cleanup, baseline, marker, control); err != nil {
			result = errors.Join(result, err)
		}
	}()
	if err := control.setDescription(ctx, baseline.id, marker); err != nil {
		return errors.New("drift change response was inconclusive")
	}
	expected := baseline
	expected.description = marker
	if live, err := control.load(ctx); err != nil || live != expected {
		return errors.New("live webmail client did not match the expected drift")
	}
	if err := control.observe(ctx); err != nil {
		return errors.New("scheduled drift observation did not pass")
	}
	return nil
}

func restoreMailDrift(ctx context.Context, baseline driftClient, marker string, control driftControl) error {
	const uncertain = "restoration of the webmail description is unverified"
	current, err := control.load(ctx)
	if err != nil || current.id != baseline.id {
		return errors.New(uncertain)
	}
	if current.description == marker {
		// Read back even when the response is lost. No retry is needed if the
		// change reached the server, and a new operator edit must stay intact.
		_ = control.setDescription(ctx, baseline.id, baseline.description)
		current, err = control.load(ctx)
	}
	if err != nil || current != baseline {
		return errors.New(uncertain)
	}
	return nil
}
