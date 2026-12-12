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
	if err := c.rebindRustFSCopyAttempt(ctx, input, run, source, true); err != nil {
		return err
	}
	for range 15 {
		cm, err := c.get(ctx, "configmap", "longhorn-system", rustFSCopyJournalName, false)
		if err != nil {
			return err
		}
		r, err := readRustFSCopyRecord(cm)
		if err != nil || !rustFSCanRestoreStoppedOriginal(r) || r.AttemptRun != run || r.AttemptSource != source ||
			r.Stage.AttemptRun != input.StageRun {
			return errors.Join(err, errRustFSCopy)
		}
		if r.Restore.Pod != (benchmarkResource{}) {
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
	if !r.Restore.Requested {
		// Release the observed original exit before changing its controller.
		if r.Phase == "source-stopped" {
			return c.rustFSCopySourceStopped(ctx, cm, r)
		}
		if _, err := c.rustFSSelectBackup(ctx, r.Original.Claim, r.Backup, time.Now()); err != nil {
			return err
		}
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
	name := "rustfs-v2-copy-" + r.Run
	pod, err := c.get(ctx, "pod", rustFSNamespace, name, true)
	if err != nil || pod == nil {
		return err
	}
	if r.Copy == (benchmarkResource{}) || benchmarkIdentity(pod) != r.Copy {
		return errRustFSCopy
	}
	desired, err := rustFSCopyPod(r.Stage, r.Run, r.Source)
	if err != nil {
		return err
	}
	expected, err := c.expectedCopyPodTopology(ctx, pod, desired, r.Stage.Node)
	if err != nil || !matchStorageCopyVolumePod(pod, pod, expected, rustFSNamespace, rustFSCopyOwner) {
		return errors.Join(err, errRustFSCopy)
	}
	return removeScratch(ctx, c, r.AttemptSource, "pod", rustFSNamespace, "/api/v1/namespaces/"+rustFSNamespace+"/pods/"+name, pod)
}
