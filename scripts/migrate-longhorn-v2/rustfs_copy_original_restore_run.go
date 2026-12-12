package main

import (
	"context"
	"errors"
	"time"
)

func runRustFSOriginalRestore(ctx context.Context, c client, run, source string, input rustFSCopyInput) error {
	if c.context != "admin@prod" || !validBenchmarkOwner(run, source) || !validCanonicalRunID(input.StageRun) ||
		!validCanonicalRunID(input.PriorAttempt) || run == input.StageRun || run == input.PriorAttempt ||
		sourceCurrent(ctx, c.run, source) != nil {
		return errRustFSCopy
	}
	ctx, cancel := context.WithTimeout(ctx, 40*time.Minute)
	defer cancel()
	complete, err := c.confirmRustFSCopyCompletion(ctx, input, source, true)
	if err != nil || complete {
		return err
	}
	if err := c.rebindRustFSCopyAttempt(ctx, input, run, source, true); err != nil {
		return err
	}
	for range 15 {
		cm, err := c.get(ctx, "configmap", "longhorn-system", rustFSCopyJournalName, false)
		if err != nil {
			return err
		}
		r, err := readRustFSCopyRecord(cm)
		if err != nil || r.AttemptRun != run || r.AttemptSource != source ||
			r.Stage.AttemptRun != input.StageRun {
			return errors.Join(err, errRustFSCopy)
		}
		if r.Restore.Pod != (benchmarkResource{}) || (r.Phase == "original-serving" && r.EarlyRestore) {
			return nil
		}
		if err := c.advanceRustFSOriginalRestore(ctx, cm, r); err != nil {
			return err
		}
	}
	return errRustFSCopy
}

func (c client) advanceRustFSOriginalRestore(ctx context.Context, cm object, r rustFSCopyRecord) error {
	if err := sourceCurrent(ctx, c.run, r.AttemptSource); err != nil {
		return err
	}
	if r.EarlyRestore {
		return c.restoreRustFSBeforeStop(ctx, cm, r)
	}
	if !r.Restore.Requested && rustFSCanRestoreBeforeStop(r) {
		if _, _, err := c.readRustFSUnstoppedOriginal(ctx, r); err == nil {
			return c.requestRustFSEarlyRestore(ctx, cm, r)
		}
		return c.recordRustFSStoppedOriginalRestore(ctx, cm, r)
	}
	if !rustFSCanRestoreStoppedOriginal(r) {
		return errRustFSCopy
	}
	if !r.Restore.Requested {
		// Restarting the retained original uses its verified native binding,
		// detached storage and ownership fence. It reads no offsite backup.
		next := r
		next.Restore.Requested = true
		return c.advanceRustFSCopy(ctx, cm, r, next)
	}
	dep, err := c.get(ctx, "deployment", rustFSNamespace, rustFSWorkload, false)
	if err != nil || benchmarkIdentity(dep) != r.Original.Deployment {
		return errors.Join(err, errRustFSCopy)
	}
	if value(dep, "spec", "replicas") != float64(0) {
		return c.finishRustFSOriginalRestore(ctx, cm, r)
	}
	if err := c.verifyRustFSCopyCustody(ctx, r); err != nil {
		return err
	}
	if r.Restore.ReplicaSet == (benchmarkResource{}) {
		if r.Phase == "source-stopped" {
			if err := c.releaseRustFSStoppedPod(ctx, r); err != nil {
				return err
			}
		}
		return c.prepareRustFSOriginalRestore(ctx, cm, r, dep)
	}
	if !rustFSRestoredOriginalTemplate(dep, r) {
		return errRustFSCopy
	}
	policy := rustFSOriginalRestoreFence(r)
	if r.Restore.Fence.BindingUID == "" {
		receipt, err := c.advanceRustFSFenceReceipt(ctx, r, policy, r.Restore.Fence)
		if err != nil {
			return err
		}
		next := r
		next.Restore.Fence = receipt
		return c.advanceRustFSCopy(ctx, cm, r, next)
	}
	return c.startRustFSOriginalRestore(ctx, r, dep, policy)
}

func (c client) recordRustFSStoppedOriginalRestore(ctx context.Context, cm object, r rustFSCopyRecord) error {
	if r.Phase != "source-stop-requested" || c.verifyRustFSCopyPaused(ctx, r) != nil {
		return errRustFSCopy
	}
	pod, err := c.get(ctx, "pod", rustFSNamespace, r.Original.Pod.Name, false)
	if err != nil {
		return err
	}
	exited, err := rustFSOriginalExitTime(pod, r.Original, r.Run, r.Source, time.Unix(r.StopRequested, 0), time.Now(), false)
	if err != nil {
		return err
	}
	next := r
	next.Phase, next.Exited = "source-stopped", exited.Unix()
	next.Restore.Requested = true
	return c.advanceRustFSCopy(ctx, cm, r, next)
}

func (c client) prepareRustFSOriginalRestore(ctx context.Context, cm object, r rustFSCopyRecord, dep object) error {
	if err := c.stopRustFSCopyForOriginalRestore(ctx, r); err != nil {
		return err
	}
	if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		return c.verifyRustFSActivationStorageDetached(ctx, r)
	}); err != nil {
		return err
	}
	if !rustFSRestoredOriginalTemplate(dep, r) {
		changes, err := rustFSOriginalRestoreTemplateChanges(dep, r)
		if err != nil {
			return err
		}
		return c.patch(ctx, "deployment", rustFSNamespace, dep, changes...)
	}
	var selected object
	if err := waitReadyWithin(ctx, 2*time.Minute, func(ctx context.Context) error {
		var err error
		selected, err = c.findRustFSOriginalRestoreReplicaSet(ctx, dep, r)
		if err != nil || selected == nil {
			return errors.Join(err, errRustFSCopy)
		}
		return nil
	}); err != nil {
		return err
	}
	next := r
	next.Restore.ReplicaSet = benchmarkIdentity(selected)
	return c.advanceRustFSCopy(ctx, cm, r, next)
}

func (c client) findRustFSOriginalRestoreReplicaSet(ctx context.Context, dep object, r rustFSCopyRecord) (object, error) {
	return c.findRustFSStoppedReplicaSet(ctx, dep, func(rs object) bool {
		return recoveredNativeObject(rs, "apps/v1", "ReplicaSet", rustFSNamespace) && rustFSOriginalRestorePodTemplate(rs, r)
	})
}

func (c client) stopRustFSCopyForOriginalRestore(ctx context.Context, r rustFSCopyRecord) error {
	if !r.Restore.Requested || !rustFSCanRestoreStoppedOriginal(r) {
		return errRustFSCopy
	}
	desired, err := rustFSDataCopyPod(r)
	if err != nil {
		return err
	}
	pod, err := c.readRustFSDataCopy(ctx, r, desired)
	if err != nil || pod == nil {
		return err
	}
	return c.removeRustFSObservedWorkload(ctx, r.AttemptSource, pod)
}
