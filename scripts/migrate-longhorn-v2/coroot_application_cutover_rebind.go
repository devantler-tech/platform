package main

import (
	"context"
	"errors"
	"time"
)

func (r corootApplicationCutoverRecord) rebind() corootApplicationRebind {
	return corootApplicationRebind{Run: r.Run, Source: r.Source, Checksum: r.Checksum, Stage: r.Stage, Owner: r.Owner}
}

func (j *corootApplicationCutoverJournal) rebindCopiedStorage(ctx context.Context, disks []cnpgRecoveryDiskBinding) error {
	r := j.record
	if j.client.context != "admin@prod" || !r.valid() ||
		(r.Phase != "storage-released" && r.Phase != "replacement-requested" && r.Phase != "replacement-created") {
		return errCorootApplicationRebind
	}
	if err := j.proveFences(ctx); err != nil {
		return err
	}
	if err := j.verifyServingPeer(ctx, disks); err != nil {
		return err
	}
	if r.Phase == "storage-released" {
		if err := j.waitForReleasableClaims(ctx, disks, 0); err != nil {
			return err
		}
		r.Phase = "replacement-requested"
		if err := j.advance(ctx, r); err != nil {
			return err
		}
	}
	if r.Phase == "replacement-requested" {
		if err := j.createReplacementClaim(ctx, disks); err != nil {
			return err
		}
	}
	r = j.record
	err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		if err := j.verifyServingPeer(ctx, disks); err != nil {
			return errors.Join(errReadinessTerminal, err)
		}
		claim, original, destination, backend, err := j.readRebindStorage(ctx, disks)
		if err != nil || benchmarkIdentity(claim) != r.Replacement {
			return errors.Join(errReadinessTerminal, err, errCorootApplicationRebind)
		}
		complete, patch, err := r.rebind().step(original, destination, backend, claim)
		if err != nil {
			return errors.Join(errReadinessTerminal, err)
		}
		if complete {
			return nil
		}
		if len(patch) != 0 {
			if _, err := j.read(ctx, r); err != nil {
				return errors.Join(errReadinessTerminal, err)
			}
			if err := sourceCurrent(ctx, j.client.run, r.AttemptSource); err != nil {
				return errors.Join(errReadinessTerminal, err)
			}
			if err := j.client.patch(ctx, "persistentvolume", "", destination, patch...); err != nil {
				return errors.Join(errReadinessTerminal, err)
			}
		}
		return errCorootApplicationRebind
	})
	if err != nil {
		return err
	}
	r.Phase = "destination-bound"
	return j.advance(ctx, r)
}

func (j *corootApplicationCutoverJournal) createReplacementClaim(ctx context.Context, disks []cnpgRecoveryDiskBinding) error {
	r := j.record
	if r.Phase != "replacement-requested" {
		return errCorootApplicationRebind
	}
	claim, original, destination, backend, err := j.readRebindStorage(ctx, disks)
	if err != nil {
		return err
	}
	binding := r.rebind()
	if claim == nil {
		desired, err := binding.replacement(original, destination, backend)
		if err != nil {
			return err
		}
		if _, err := j.read(ctx, r); err != nil {
			return err
		}
		created, err := j.client.create(ctx, r.AttemptSource, desired)
		if err != nil {
			return err
		}
		claim, original, destination, backend, err = j.readRebindStorage(ctx, disks)
		if err != nil || benchmarkIdentity(claim) != benchmarkIdentity(created) {
			return errors.Join(err, errCorootApplicationRebind)
		}
	}
	if _, _, err := binding.step(original, destination, backend, claim); err != nil {
		return err
	}
	r.Phase, r.Replacement = "replacement-created", benchmarkIdentity(claim)
	return j.advance(ctx, r)
}

func (j corootApplicationCutoverJournal) readRebindStorage(ctx context.Context, disks []cnpgRecoveryDiskBinding) (claim, original, destination, backend object, err error) {
	r := j.record
	targets := r.claimReleaseTargets()
	stage := corootApplicationStage{c: j.client, record: r.Stage}
	for _, target := range targets {
		if err := stage.verifyNoCSIAttachments(ctx, target.pv.Name, target.handle); err != nil {
			return nil, nil, nil, nil, err
		}
	}
	if err := j.verifyProviderDetached(ctx); err != nil {
		return nil, nil, nil, nil, err
	}
	backend, err = j.readDetachedDestination(ctx, disks)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	original, err = j.client.get(ctx, "persistentvolume", "", targets[0].pv.Name, false)
	if err != nil || !targets[0].matches(nil, original) {
		return nil, nil, nil, nil, errors.Join(err, errCorootApplicationRebind)
	}
	destination, err = j.client.get(ctx, "persistentvolume", "", targets[1].pv.Name, false)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	claim, err = j.client.get(ctx, "persistentvolumeclaim", targets[0].claim.Namespace, targets[0].claim.Name, true)
	return claim, original, destination, backend, err
}
