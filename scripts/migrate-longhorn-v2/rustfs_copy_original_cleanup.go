package main

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"time"
)

const rustFSDeploymentOwnerPath = "/metadata/annotations/storage.platform.devantler.tech~1rustfs-copy-owner"

func (c client) restoreRustFSBeforeStop(ctx context.Context, cm object, r rustFSCopyRecord) error {
	if !r.EarlyRestore || !rustFSCanRestoreBeforeStop(r) || sourceCurrent(ctx, c.run, r.AttemptSource) != nil {
		return errRustFSCopy
	}
	current, err := c.get(ctx, "configmap", "longhorn-system", rustFSCopyJournalName, false)
	actual, decodeErr := readRustFSCopyRecord(current)
	if err != nil || decodeErr != nil || benchmarkIdentity(current) != benchmarkIdentity(cm) || actual != r {
		return errors.Join(err, decodeErr, errRustFSCopy)
	}
	if r.EarlyCleanupComplete {
		return c.finishRustFSEarlyRestore(ctx, cm, r)
	}
	var deployment, writer object
	if err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		var err error
		deployment, writer, err = c.readRustFSUnstoppedOriginal(ctx, r)
		return err
	}); err != nil {
		return err
	}
	if err := c.removeRustFSEarlyMarker(ctx, r); err != nil {
		return err
	}
	if err := c.verifyRustFSStageDetached(ctx, r.Stage); err != nil {
		return err
	}
	if value(deployment, "spec", "replicas") == float64(0) {
		return c.reverseRustFSUnfinishedStop(ctx, r, deployment, writer)
	}
	held, err := c.get(ctx, "pod", rustFSNamespace, r.Original.Pod.Name, true)
	if err != nil {
		return err
	}
	if rustFSOwnsCopyExitHold(held, r) {
		if benchmarkIdentity(held) != benchmarkIdentity(writer) || value(held, "metadata", "deletionTimestamp") != nil {
			return errRustFSCopy
		}
		finalizers, _ := value(held, "metadata", "finalizers").([]any)
		index := slices.Index(finalizers, any(rustFSCopyExitHold))
		if index < 0 {
			return errRustFSCopy
		}
		if err := c.patch(ctx, "pod", rustFSNamespace, held,
			object{"op": "test", "path": "/metadata/finalizers", "value": finalizers},
			object{"op": "replace", "path": "/metadata/finalizers", "value": slices.Delete(slices.Clone(finalizers), index, index+1)},
			object{"op": "remove", "path": "/metadata/annotations/storage.platform.devantler.tech~1rustfs-copy-owner"}); err != nil {
			return err
		}
	} else if value(held, "metadata", "annotations", rustFSCopyOwner) != nil ||
		value(writer, "metadata", "annotations", rustFSCopyOwner) != nil {
		return errRustFSCopy
	}
	if err := c.removeRustFSEarlyFences(ctx, r); err != nil {
		return err
	}
	next := r
	next.EarlyCleanupComplete = true
	return c.advanceRustFSCopy(ctx, cm, r, next)
}

func (c client) readRustFSUnstoppedOriginal(ctx context.Context, r rustFSCopyRecord) (object, object, error) {
	deployment, err := c.get(ctx, "deployment", rustFSNamespace, rustFSWorkload, false)
	if err != nil {
		return nil, nil, err
	}
	_, paused, err := c.observeRustFSService(ctx, r)
	zeroReplicas := value(deployment, "spec", "replicas") == float64(0)
	if err != nil || zeroReplicas && !paused {
		return nil, nil, errors.Join(err, errRustFSCopy)
	}
	releaseOK := func(release object) bool {
		return rustFSRecordedRelease(release, r) &&
			(rustFSOwnsRecordedPause(release, r) || !zeroReplicas && rustFSReleaseReady(release))
	}
	deploymentOK := func(current object) bool {
		if benchmarkIdentity(current) != r.Original.Deployment ||
			text(current, "metadata", "resourceVersion") != text(deployment, "metadata", "resourceVersion") {
			return false
		}
		if zeroReplicas {
			return rustFSExactUnfinishedStopDeployment(current, r)
		}
		return rustFSDeploymentReady(current) && value(current, "metadata", "annotations", rustFSCopyOwner) == nil
	}
	markerPod, err := rustFSMutationMarkerPod(r.Stage, r.Original, r.Run, r.Source)
	if err != nil {
		return nil, nil, err
	}
	marker, err := c.readRustFSCopyMarker(ctx, r, markerPod)
	if err != nil {
		return nil, nil, err
	}
	current, err := readRustFSSourceWithDeployment(ctx, c, releaseOK, deploymentOK, !paused, benchmarkIdentity(marker))
	if err != nil || current.Claim != r.Original.Claim || current.PV != r.Original.PV || current.Volume != r.Original.Volume {
		return nil, nil, errors.Join(err, errRustFSCopy)
	}
	pvs, err := c.list(ctx, "persistentvolumes", "")
	if err != nil {
		return nil, nil, err
	}
	if _, err := uniqueCSIVolumePV(pvs, current.PV, "driver.longhorn.io", current.Volume.Name, errRustFSCopy); err != nil {
		return nil, nil, err
	}
	if err := c.verifyRustFSObjectRead(ctx, current.Pod); err != nil {
		return nil, nil, err
	}
	writer, err := c.get(ctx, "pod", rustFSNamespace, current.Pod.Name, false)
	if err != nil || !recoveredNativeObject(writer, "v1", "Pod", rustFSNamespace) || !rustFSOwnsOriginalPod(writer, current) ||
		rustFSOriginalContainer(writer, current) == nil || zeroReplicas && !rustFSOwnsCopyExitHold(writer, r) {
		return nil, nil, errors.Join(err, errRustFSCopy)
	}
	if err := c.verifyRustFSClientRoutes(ctx, writer, !paused); err != nil {
		return nil, nil, err
	}
	return deployment, writer, nil
}

func rustFSExactUnfinishedStopDeployment(deployment object, r rustFSCopyRecord) bool {
	return r.Phase == "source-stop-requested" && r.Exited == 0 &&
		recoveredNativeObject(deployment, "apps/v1", "Deployment", rustFSNamespace) &&
		benchmarkIdentity(deployment) == r.Original.Deployment && value(deployment, "spec", "replicas") == float64(0) &&
		value(deployment, "metadata", "generation") == float64(r.Original.Generation+1) &&
		text(deployment, "metadata", "annotations", rustFSCopyOwner) == r.Run+":"+r.Source &&
		rustFSDataMount(valueObject(deployment, "spec", "template", "spec"))
}

func (c client) reverseRustFSUnfinishedStop(ctx context.Context, r rustFSCopyRecord, deployment, writer object) error {
	if !r.EarlyRestore || !rustFSExactUnfinishedStopDeployment(deployment, r) || !rustFSOwnsCopyExitHold(writer, r) {
		return errRustFSCopy
	}
	if err := c.verifyRustFSServicePaused(ctx, r); err != nil {
		return err
	}
	if err := c.verifyRustFSCopyCustody(ctx, r); err != nil {
		return err
	}
	shutdown, err := rustFSCopyShutdownFence(r.Original.Pod, r.Run)
	if err != nil {
		return err
	}
	if err := proveReferenceFenceOnServingAPIs(ctx, c, r.AttemptSource, r.Stage.AttemptRun, shutdown, r.ShutdownFence,
		func(ctx context.Context, peer *http.Client, address *url.URL) error {
			return probeRustFSShutdownAdmission(ctx, peer, address, r, writer, shutdown)
		}); err != nil {
		return err
	}
	// Keep the shutdown fence and exit hold while returning the original
	// Deployment to one replica. This attempt never requests Pod deletion.
	current, err := c.get(ctx, "pod", rustFSNamespace, r.Original.Pod.Name, false)
	if err != nil {
		return err
	}
	changes, err := rustFSReverseStopChanges(deployment, current, r)
	if err != nil {
		return err
	}
	return c.patch(ctx, "deployment", rustFSNamespace, deployment, changes...)
}

func rustFSReverseStopChanges(deployment, pod object, r rustFSCopyRecord) ([]object, error) {
	if !r.EarlyRestore || !rustFSExactUnfinishedStopDeployment(deployment, r) ||
		!rustFSOwnsCopyExitHold(pod, r) || value(pod, "metadata", "deletionTimestamp") != nil {
		return nil, errRustFSCopy
	}
	if _, err := rustFSRunningProcess(pod); err != nil {
		return nil, err
	}
	return []object{
		{"op": "test", "path": "/spec/replicas", "value": 0},
		{"op": "test", "path": rustFSDeploymentOwnerPath, "value": r.Run + ":" + r.Source},
		{"op": "replace", "path": "/spec/replicas", "value": 1},
		{"op": "remove", "path": rustFSDeploymentOwnerPath},
	}, nil
}

func (c client) finishRustFSEarlyRestore(ctx context.Context, cm object, r rustFSCopyRecord) error {
	if err := c.verifyRustFSStageDetached(ctx, r.Stage); err != nil {
		return err
	}
	_, paused, err := c.observeRustFSService(ctx, r)
	if err != nil {
		return err
	}
	if paused {
		if err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
			return c.verifyRustFSEarlyOriginalAvailable(ctx, r, false)
		}); err != nil {
			return err
		}
		if err := c.openRustFSService(ctx, r); err != nil {
			return err
		}
	}
	if err := c.restoreRustFSOriginalRelease(ctx, r); err != nil {
		return err
	}
	if err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		return c.verifyRustFSEarlyOriginalAvailable(ctx, r, true)
	}); err != nil {
		return err
	}
	next := r
	next.Phase = "original-serving"
	return c.advanceRustFSCopy(ctx, cm, r, next)
}

func (c client) verifyRustFSEarlyOriginalAvailable(ctx context.Context, r rustFSCopyRecord, exposed bool) error {
	releaseReady := func(release object) bool {
		return rustFSRecordedRelease(release, r) &&
			(rustFSReleaseReady(release) || (!exposed && rustFSOwnsRecordedPause(release, r)))
	}
	deploymentReady := func(deployment object) bool {
		return rustFSDeploymentReady(deployment) && value(deployment, "metadata", "annotations", rustFSCopyOwner) == nil
	}
	before, err := readRustFSSourceWithDeployment(ctx, c, releaseReady, deploymentReady, exposed, benchmarkResource{})
	if err != nil || before.Claim != r.Original.Claim || before.PV != r.Original.PV ||
		before.Volume != r.Original.Volume || before.Deployment != r.Original.Deployment {
		return errors.Join(err, errRustFSCopy)
	}
	pod, err := c.get(ctx, "pod", rustFSNamespace, before.Pod.Name, false)
	if err != nil || !rustFSOwnsOriginalPod(pod, before) {
		return errors.Join(err, errRustFSCopy)
	}
	if err := c.verifyRustFSClientRoutes(ctx, pod, exposed); err != nil {
		return err
	}
	if err := c.verifyRustFSObjectRead(ctx, before.Pod); err != nil {
		return err
	}
	after, err := readRustFSSourceWithDeployment(ctx, c, releaseReady, deploymentReady, exposed, benchmarkResource{})
	if err != nil || after != before {
		return errors.Join(err, errRustFSCopy)
	}
	return nil
}

func rustFSCanRestoreBeforeStop(r rustFSCopyRecord) bool {
	return r.valid() && rustFSBeforeStop(r.Phase)
}

func rustFSBeforeStop(phase string) bool {
	return phase == "qualified" || phase == "marker-requested" || phase == "marker-observed" || phase == "source-stop-requested"
}

func (c client) removeRustFSEarlyMarker(ctx context.Context, r rustFSCopyRecord) error {
	if !rustFSCanRestoreBeforeStop(r) {
		return errRustFSCopy
	}
	desired, err := rustFSMutationMarkerPod(r.Stage, r.Original, r.Run, r.Source)
	if err != nil {
		return err
	}
	pod, err := c.readRustFSCopyMarker(ctx, r, desired)
	if err != nil || pod == nil {
		return err
	}
	return c.removeRustFSObservedWorkload(ctx, r.AttemptSource, pod)
}

func (c client) removeRustFSEarlyFences(ctx context.Context, r rustFSCopyRecord) error {
	policies, err := rustFSCopyPolicies(r)
	if err != nil {
		return err
	}
	receipts := r.stopFenceReceipts()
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
