package main

import (
	"context"
	"errors"
	"slices"
	"time"
)

func (c client) restoreRustFSBeforeStop(ctx context.Context, cm object, r rustFSCopyRecord) error {
	if !rustFSCanRestoreBeforeStop(r) || sourceCurrent(ctx, c.run, r.AttemptSource) != nil {
		return errRustFSCopy
	}
	current, err := c.get(ctx, "configmap", "longhorn-system", rustFSCopyJournalName, false)
	actual, decodeErr := readRustFSCopyRecord(current)
	if err != nil || decodeErr != nil || benchmarkIdentity(current) != benchmarkIdentity(cm) || actual != r {
		return errors.Join(err, decodeErr, errRustFSCopy)
	}
	deployment, err := c.get(ctx, "deployment", rustFSNamespace, rustFSWorkload, false)
	if err != nil || benchmarkIdentity(deployment) != r.Original.Deployment || !rustFSDeploymentReady(deployment) ||
		value(deployment, "metadata", "annotations", rustFSCopyOwner) != nil {
		return errors.Join(err, errRustFSCopy)
	}
	writer, err := c.get(ctx, "pod", rustFSNamespace, r.Original.Pod.Name, false)
	if err != nil || !rustFSOwnsOriginalPod(writer, r.Original) || !conditionsTrue(valueObject(writer, "status"), "Ready") ||
		value(writer, "metadata", "deletionTimestamp") != nil || rustFSOriginalContainer(writer, r.Original) == nil {
		return errors.Join(err, errRustFSCopy)
	}
	if err := c.removeRustFSEarlyMarker(ctx, r); err != nil {
		return err
	}
	if err := c.verifyRustFSStageDetached(ctx, r.Stage); err != nil {
		return err
	}
	if rustFSOwnsCopyExitHold(writer, r) {
		finalizers, _ := value(writer, "metadata", "finalizers").([]any)
		index := slices.Index(finalizers, any(rustFSCopyExitHold))
		if index < 0 {
			return errRustFSCopy
		}
		if err := c.patch(ctx, "pod", rustFSNamespace, writer,
			object{"op": "test", "path": "/metadata/finalizers", "value": finalizers},
			object{"op": "replace", "path": "/metadata/finalizers", "value": slices.Delete(slices.Clone(finalizers), index, index+1)},
			object{"op": "remove", "path": "/metadata/annotations/storage.platform.devantler.tech~1rustfs-copy-owner"}); err != nil {
			return err
		}
	} else if value(writer, "metadata", "annotations", rustFSCopyOwner) != nil {
		return errRustFSCopy
	}
	if err := c.removeRustFSEarlyFences(ctx, r); err != nil {
		return err
	}
	if err := c.restoreRustFSOriginalRelease(ctx, r); err != nil {
		return err
	}
	witness, err := c.rustFSObjectWitness(ctx, r.Original.Pod)
	if err != nil || !retentionDigest.MatchString(witness) {
		return errors.Join(err, errRustFSObjectStore)
	}
	live, err := readRustFSSource(ctx, c)
	if err != nil || live != r.Original {
		return errors.Join(err, errRustFSCopy)
	}
	next := r
	next.Phase = "original-serving"
	return c.advanceRustFSCopy(ctx, cm, r, next)
}

func rustFSCanRestoreBeforeStop(r rustFSCopyRecord) bool {
	return r.valid() && (r.Phase == "qualified" || r.Phase == "marker-requested" || r.Phase == "marker-observed")
}

func (c client) removeRustFSEarlyMarker(ctx context.Context, r rustFSCopyRecord) error {
	name := "rustfs-v2-marker-" + r.Run
	pod, err := c.get(ctx, "pod", rustFSNamespace, name, true)
	if err != nil || pod == nil {
		return err
	}
	if r.Marker == (benchmarkResource{}) || benchmarkIdentity(pod) != r.Marker ||
		text(pod, "metadata", "annotations", rustFSCopyOwner) != r.Run+":"+r.Source {
		return errRustFSCopy
	}
	desired, err := rustFSMutationMarkerPod(r.Stage, r.Original, r.Run, r.Source)
	if err != nil {
		return err
	}
	expected, err := c.expectedCopyPodTopology(ctx, pod, desired, r.Original.Node)
	if err != nil || !matchStorageCopyVolumePod(pod, pod, expected, rustFSNamespace, rustFSCopyOwner) {
		return errors.Join(err, errRustFSCopy)
	}
	return removeScratch(ctx, c, r.AttemptSource, "pod", rustFSNamespace, "/api/v1/namespaces/"+rustFSNamespace+"/pods/"+name, pod)
}

func (c client) removeRustFSEarlyFences(ctx context.Context, r rustFSCopyRecord) error {
	policies, err := rustFSCopyPolicies(r)
	if err != nil {
		return err
	}
	receipts := []benchmarkFenceReceipt{r.ShutdownFence, r.ConsumerFence}
	for index, policy := range policies {
		if err := c.removeRustFSCopyFence(ctx, r, policy, receipts[index]); err != nil {
			return err
		}
	}
	return nil
}

func (c client) restoreRustFSOriginalRelease(ctx context.Context, r rustFSCopyRecord) error {
	release, err := c.get(ctx, "helmrelease", rustFSNamespace, rustFSRelease, false)
	if err != nil || !rustFSRecordedRelease(release, r) {
		return errors.Join(err, errRustFSCopy)
	}
	if rustFSOwnsRecordedPause(release, r) {
		changes, err := rustFSReleaseResumeChanges(release, r.Original.Release, r.Run, r.Source, r.ExplicitHelmSuspend)
		if err != nil {
			return err
		}
		if err := sourceCurrent(ctx, c.run, r.AttemptSource); err != nil {
			return err
		}
		if err := c.patch(ctx, "helmrelease", rustFSNamespace, release, changes...); err != nil {
			return err
		}
	}
	return waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		current, err := c.get(ctx, "helmrelease", rustFSNamespace, rustFSRelease, false)
		observedSuspend := value(current, "spec", "suspend")
		if err != nil || !rustFSRecordedRelease(current, r) || !rustFSReleaseReady(current) ||
			value(current, "metadata", "annotations", rustFSCopyOwner) != nil ||
			(r.ExplicitHelmSuspend && observedSuspend != false || !r.ExplicitHelmSuspend && observedSuspend != nil) {
			return errors.Join(err, errRustFSCopy)
		}
		return nil
	})
}
