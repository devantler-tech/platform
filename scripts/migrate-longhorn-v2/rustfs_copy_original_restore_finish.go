package main

import (
	"context"
	"errors"
	"time"
)

func (c client) finishRustFSOriginalRestore(ctx context.Context, cm object, r rustFSCopyRecord) error {
	if !rustFSCanRestoreStoppedOriginal(r) || !r.Restore.Requested ||
		r.Restore.ReplicaSet == (benchmarkResource{}) || r.Restore.Fence.BindingUID == "" {
		return errRustFSCopy
	}
	var original rustFSSource
	if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		var err error
		original, err = c.proveRustFSOriginalRestored(ctx, r, true)
		return err
	}); err != nil {
		return err
	}
	release, err := c.get(ctx, "helmrelease", rustFSNamespace, rustFSRelease, false)
	if err != nil || !rustFSRecordedRelease(release, r) {
		return errors.Join(err, errRustFSCopy)
	}
	if rustFSOwnsRecordedPause(release, r) && original.ReplicaSet != r.Restore.ReplicaSet {
		return errRustFSCopy
	}
	if err := c.removeRustFSCopyFence(ctx, r, rustFSOriginalRestoreFence(r), r.Restore.Fence); err != nil {
		return err
	}
	if err := c.restoreRustFSOriginalRelease(ctx, r); err != nil {
		return err
	}
	if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		var err error
		original, err = c.proveRustFSOriginalRestored(ctx, r, false)
		return err
	}); err != nil {
		return err
	}
	next := r
	next.Restore.Pod = original.Pod
	return c.advanceRustFSCopy(ctx, cm, r, next)
}

func (c client) proveRustFSOriginalRestored(ctx context.Context, r rustFSCopyRecord, allowPaused bool) (rustFSSource, error) {
	var zero rustFSSource
	releaseReady := func(release object) bool {
		return rustFSRecordedRelease(release, r) &&
			(rustFSReleaseReady(release) || (allowPaused && rustFSOwnsRecordedPause(release, r)))
	}
	before, err := readRustFSSourceWithRelease(ctx, c, releaseReady)
	if err != nil || before.Claim != r.Original.Claim || before.PV != r.Original.PV || before.Volume != r.Original.Volume ||
		before.Deployment != r.Original.Deployment || before.Pod == r.Original.Pod || before.Container == r.Original.Container {
		return zero, errors.Join(err, errRustFSCopy)
	}
	witness, err := c.rustFSObjectWitness(ctx, before.Pod)
	if err != nil || witness != r.ObjectWitness {
		return zero, errors.Join(err, errRustFSObjectStore)
	}
	after, err := readRustFSSourceWithRelease(ctx, c, releaseReady)
	if err != nil || after != before {
		return zero, errors.Join(err, errRustFSCopy)
	}
	if err := c.verifyRustFSStageDetached(ctx, r.Stage); err != nil {
		return zero, err
	}
	return after, nil
}
