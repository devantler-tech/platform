package main

import (
	"context"
	"errors"
	"time"
)

func (j *corootClickHouseCutoverJournal) bindCopiedClaim(ctx context.Context) error {
	if j.client.context != "admin@prod" {
		return errCorootClickHouseCutover
	}
	if err := j.proveFences(ctx); err != nil {
		return err
	}
	if err := j.verifyServingPeer(ctx); err != nil {
		return err
	}
	r := j.record
	if r.Phase == "claims-released" {
		r.Phase = "replacement-create-requested"
		if err := j.advance(ctx, r); err != nil {
			return err
		}
	}
	if r.Phase == "replacement-create-requested" {
		if err := j.createCopiedClaim(ctx); err != nil {
			return err
		}
		r = j.record
	}
	if r.Phase == "replacement-created" {
		r.Phase = "destination-rebind-requested"
		if err := j.advance(ctx, r); err != nil {
			return err
		}
	}
	if r.Phase != "destination-rebind-requested" {
		return errCorootClickHouseCutover
	}
	err := waitReadyWithin(ctx, 90*time.Second, func(ctx context.Context) error {
		original, destination, backend, replacement, err := j.rebindAssets(ctx)
		if err != nil || benchmarkIdentity(replacement) != r.Replacement {
			return errors.Join(errReadinessTerminal, err, errCorootClickHouseCutover)
		}
		bound, changes, err := r.Rebind.step(original, destination, backend, replacement)
		if err != nil {
			return errors.Join(errReadinessTerminal, err)
		}
		if bound {
			return j.verifyServingPeer(ctx)
		}
		if len(changes) == 0 {
			return errCorootClickHouseCutover
		}
		if err := j.verifyServingPeer(ctx); err != nil {
			return errors.Join(errReadinessTerminal, err)
		}
		if err := sourceCurrent(ctx, j.client.run, r.AttemptSource); err != nil {
			return errors.Join(errReadinessTerminal, err)
		}
		if err := j.client.patch(ctx, "persistentvolume", "", destination, changes...); err != nil && !errors.Is(err, errConflict) {
			return errors.Join(errReadinessTerminal, err)
		}
		return errCorootClickHouseCutover
	})
	if err != nil {
		return err
	}
	r.Phase = "destination-bound"
	return j.advance(ctx, r)
}

func (j *corootClickHouseCutoverJournal) createCopiedClaim(ctx context.Context) error {
	r := j.record
	original, destination, backend, replacement, err := j.rebindAssets(ctx)
	if err != nil {
		return err
	}
	desired, err := r.Rebind.replacement(original, destination, backend)
	if err != nil {
		return err
	}
	if replacement == nil {
		replacement, err = j.client.create(ctx, r.AttemptSource, desired)
		if err != nil {
			return err
		}
	}
	_, changes, err := r.Rebind.step(original, destination, backend, replacement)
	if err != nil || len(changes) == 0 {
		return errors.Join(err, errCorootClickHouseCutover)
	}
	r.Phase, r.Replacement = "replacement-created", benchmarkIdentity(replacement)
	return j.advance(ctx, r)
}

func (j corootClickHouseCutoverJournal) rebindAssets(ctx context.Context) (object, object, object, object, error) {
	r := j.record.Rebind
	coroot, err := j.client.get(ctx, "coroots.coroot.com", corootClickHouseNamespace, r.Coroot.Name, false)
	if err != nil || !recoveredNativeObject(coroot, "coroot.com/v1", "Coroot", corootClickHouseNamespace) ||
		benchmarkIdentity(coroot) != r.Coroot {
		return nil, nil, nil, nil, errors.Join(err, errCorootClickHouseCutover)
	}
	original, err := j.client.get(ctx, "persistentvolume", "", r.OriginalPV.Name, false)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	destination, err := j.client.get(ctx, "persistentvolume", "", r.DestinationPV.Name, false)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	backend, err := j.readDetachedDestination(ctx)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	replacement, err := j.client.get(ctx, "persistentvolumeclaim", corootClickHouseNamespace, r.OriginalClaim.Name, true)
	return original, destination, backend, replacement, err
}
