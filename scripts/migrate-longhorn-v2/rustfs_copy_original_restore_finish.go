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
	if err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		return c.releaseRustFSOriginalDeploymentOwner(ctx, r)
	}); err != nil {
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

func (c client) releaseRustFSOriginalDeploymentOwner(ctx context.Context, r rustFSCopyRecord) error {
	deployment, err := c.get(ctx, "deployment", rustFSNamespace, rustFSWorkload, false)
	if err != nil || !rustFSDeploymentReady(deployment) || benchmarkIdentity(deployment) != r.Original.Deployment {
		return errors.Join(err, errRustFSCopy)
	}
	owner := value(deployment, "metadata", "annotations", rustFSCopyOwner)
	if owner == nil {
		return nil
	}
	if owner != r.Run+":"+r.Source || sourceCurrent(ctx, c.run, r.AttemptSource) != nil {
		return errors.Join(errReadinessTerminal, errRustFSCopy)
	}
	return c.patch(ctx, "deployment", rustFSNamespace, deployment,
		object{"op": "test", "path": rustFSDeploymentOwnerPath, "value": owner},
		object{"op": "remove", "path": rustFSDeploymentOwnerPath})
}

func (c client) proveRustFSOriginalRestored(ctx context.Context, r rustFSCopyRecord, allowPaused, held bool) (rustFSSource, error) {
	var zero rustFSSource
	if held {
		if err := c.verifyRustFSServicePaused(ctx, r); err != nil {
			return zero, err
		}
	}
	releaseReady := func(release object) bool {
		return rustFSRecordedRelease(release, r) &&
			(rustFSReleaseReady(release) || (allowPaused && rustFSOwnsRecordedPause(release, r)))
	}
	deploymentReady := func(deployment object) bool {
		return rustFSDeploymentReady(deployment) &&
			(allowPaused || value(deployment, "metadata", "annotations", rustFSCopyOwner) == nil)
	}
	before, err := readRustFSSourceWithDeployment(ctx, c, releaseReady, deploymentReady, !held, benchmarkResource{})
	if err != nil || before.Claim != r.Original.Claim || before.PV != r.Original.PV || before.Volume != r.Original.Volume ||
		before.Deployment != r.Original.Deployment || before.Pod == r.Original.Pod || before.Container == r.Original.Container {
		return zero, errors.Join(err, errRustFSCopy)
	}
	pod, err := c.get(ctx, "pod", rustFSNamespace, before.Pod.Name, false)
	if err != nil || !rustFSOwnsOriginalPod(pod, before) {
		return zero, errors.Join(err, errRustFSCopy)
	}
	if err := c.verifyRustFSClientRoutes(ctx, pod, !held); err != nil {
		return zero, err
	}
	if held {
		// The same retained binding can contain writes accepted before the
		// hold. The stopped source's older S3 sample is only a preflight check.
		if _, err := c.rustFSObjectWitness(ctx, before.Pod); err != nil {
			return zero, err
		}
	} else if err := c.verifyRustFSObjectRead(ctx, before.Pod); err != nil {
		return zero, err
	}
	after, err := readRustFSSourceWithDeployment(ctx, c, releaseReady, deploymentReady, !held, benchmarkResource{})
	if err != nil || after != before {
		return zero, errors.Join(err, errRustFSCopy)
	}
	if err := c.verifyRustFSStageDetached(ctx, r.Stage); err != nil {
		return zero, err
	}
	if held {
		if err := c.verifyRustFSServicePaused(ctx, r); err != nil {
			return zero, err
		}
	}
	return after, nil
}
