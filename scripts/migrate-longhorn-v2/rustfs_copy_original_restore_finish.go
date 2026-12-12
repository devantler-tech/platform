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
	if r.Restore.VerifiedPod == (benchmarkResource{}) {
		if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
			var err error
			original, err = c.proveRustFSOriginalRestored(ctx, r, true, true)
			return err
		}); err != nil {
			return err
		}
		if original.ReplicaSet != r.Restore.ReplicaSet {
			return errRustFSCopy
		}
		next := r
		next.Restore.VerifiedPod = original.Pod
		return c.advanceRustFSCopy(ctx, cm, r, next)
	}
	release, err := c.get(ctx, "helmrelease", rustFSNamespace, rustFSRelease, false)
	if err != nil || !rustFSRecordedRelease(release, r) {
		return errors.Join(err, errRustFSCopy)
	}
	_, paused, err := c.observeRustFSService(ctx, r)
	if err != nil {
		return err
	}
	if paused {
		if err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
			original, err := c.proveRustFSOriginalRestored(ctx, r, true, true)
			if err != nil || original.ReplicaSet != r.Restore.ReplicaSet {
				return errors.Join(err, errRustFSCopy)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if err := c.removeRustFSCopyFence(ctx, r, rustFSOriginalRestoreFence(r), r.Restore.Fence); err != nil {
		return err
	}
	if err := c.removeRustFSCopyFence(ctx, r, rustFSVolumeAliasFence(r), r.PVFence); err != nil {
		return err
	}
	if err := c.openRustFSService(ctx, r); err != nil {
		return err
	}
	if err := c.removeRustFSCopyFence(ctx, r, rustFSHelmProgressFence(r), r.HelmFence); err != nil {
		return err
	}
	if err := c.restoreRustFSOriginalRelease(ctx, r); err != nil {
		return err
	}
	if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		var err error
		original, err = c.proveRustFSOriginalRestored(ctx, r, false, false)
		return err
	}); err != nil {
		return err
	}
	next := r
	next.Restore.Pod = original.Pod
	return c.advanceRustFSCopy(ctx, cm, r, next)
}

func (c client) proveRustFSOriginalRestored(ctx context.Context, r rustFSCopyRecord, allowPaused, requireMatchingWitness bool) (rustFSSource, error) {
	var zero rustFSSource
	if requireMatchingWitness {
		if err := c.verifyRustFSServicePaused(ctx, r); err != nil {
			return zero, err
		}
	}
	releaseReady := func(release object) bool {
		return rustFSRecordedRelease(release, r) &&
			(rustFSReleaseReady(release) || (allowPaused && rustFSOwnsRecordedPause(release, r)))
	}
	before, err := readRustFSSourceWithRoute(ctx, c, releaseReady, !requireMatchingWitness)
	if err != nil || before.Claim != r.Original.Claim || before.PV != r.Original.PV || before.Volume != r.Original.Volume ||
		before.Deployment != r.Original.Deployment || before.Pod == r.Original.Pod || before.Container == r.Original.Container {
		return zero, errors.Join(err, errRustFSCopy)
	}
	pod, err := c.get(ctx, "pod", rustFSNamespace, before.Pod.Name, false)
	if err != nil || !rustFSOwnsOriginalPod(pod, before) {
		return zero, errors.Join(err, errRustFSCopy)
	}
	if err := c.verifyRustFSClientRoutes(ctx, pod, !requireMatchingWitness); err != nil {
		return zero, err
	}
	if requireMatchingWitness {
		witness, err := c.rustFSObjectWitness(ctx, before.Pod)
		if err != nil || witness != r.ObjectWitness {
			return zero, errors.Join(err, errRustFSObjectStore)
		}
	} else if err := c.verifyRustFSObjectRead(ctx, before.Pod); err != nil {
		return zero, err
	}
	after, err := readRustFSSourceWithRoute(ctx, c, releaseReady, !requireMatchingWitness)
	if err != nil || after != before {
		return zero, errors.Join(err, errRustFSCopy)
	}
	if err := c.verifyRustFSStageDetached(ctx, r.Stage); err != nil {
		return zero, err
	}
	if requireMatchingWitness {
		if err := c.verifyRustFSServicePaused(ctx, r); err != nil {
			return zero, err
		}
	}
	return after, nil
}
