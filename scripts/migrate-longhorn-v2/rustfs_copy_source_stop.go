package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"
)

func (c client) rustFSCopyRequestStop(ctx context.Context, cm object, r rustFSCopyRecord) error {
	if r.Phase != "marker-observed" {
		return errRustFSCopy
	}
	policies, err := rustFSCopyPolicies(r)
	if err != nil {
		return err
	}
	release, err := c.get(ctx, "helmrelease", rustFSNamespace, rustFSRelease, false)
	if err != nil {
		return err
	}
	if !rustFSRecordedRelease(release, r) {
		return errRustFSCopy
	}
	paused := rustFSOwnsRecordedPause(release, r)
	if !paused {
		if err := c.closeRustFSMarkerWitness(ctx, r); err != nil {
			return err
		}
	}
	for index, receipt := range r.stopFenceReceipts() {
		if receipt.BindingUID == "" {
			return c.advanceRustFSCopyFence(ctx, cm, r, policies[index], index)
		}
		if _, err := observeBenchmarkReferenceFence(ctx, c, policies[index], receipt); err != nil {
			return err
		}
	}
	pod, err := c.get(ctx, "pod", rustFSNamespace, r.Original.Pod.Name, false)
	if err != nil || !rustFSOwnsOriginalPod(pod, r.Original) || rustFSOriginalContainer(pod, r.Original) == nil {
		return errors.Join(err, errRustFSCopy)
	}
	if !paused {
		proof, err := c.proveRustFSCopyFences(ctx, r, policies, pod)
		if err != nil {
			return err
		}
		if (value(release, "spec", "suspend") != nil) != r.ExplicitHelmSuspend {
			return errRustFSCopy
		}
		changes, err := rustFSReleasePauseChanges(release, r.Original.Release, r.Run, r.Source)
		if err != nil {
			return err
		}
		if err := c.rebindRustFSCopyFences(ctx, r, policies, proof); err != nil {
			return err
		}
		return c.patch(ctx, "helmrelease", rustFSNamespace, release, changes...)
	}
	if !rustFSOwnsCopyExitHold(pod, r) {
		edits, err := rustFSCopyHoldChanges(pod, r.Original, r.Run, r.Source)
		if err != nil {
			return err
		}
		if err := sourceCurrent(ctx, c.run, r.AttemptSource); err != nil {
			return err
		}
		return c.patch(ctx, "pod", rustFSNamespace, pod, edits...)
	}
	pausedService, err := c.pauseRustFSService(ctx, r)
	if err != nil || !pausedService {
		return err
	}
	if err := c.verifyRustFSClientRoutes(ctx, pod, false); err != nil {
		return err
	}
	if _, err := c.rustFSSelectBackup(ctx, r.Original.Claim, r.Backup, time.Now()); err != nil {
		return err
	}
	witness, err := c.rustFSObjectWitness(ctx, r.Original.Pod)
	if err != nil {
		return errors.Join(err, errRustFSObjectStore)
	}
	if err := c.verifyRustFSServicePaused(ctx, r); err != nil {
		return err
	}
	if err := c.verifyRustFSClientRoutes(ctx, pod, false); err != nil {
		return err
	}
	next := r
	next.Phase, next.StopRequested = "source-stop-requested", time.Now().Unix()
	next.ObjectWitness = witness
	return c.advanceRustFSCopy(ctx, cm, r, next)
}

func rustFSOwnsCopyExitHold(pod object, r rustFSCopyRecord) bool {
	finalizers, _ := value(pod, "metadata", "finalizers").([]any)
	return rustFSOwnsOriginalPod(pod, r.Original) &&
		slices.Contains(finalizers, any(rustFSCopyExitHold)) &&
		text(pod, "metadata", "annotations", rustFSCopyOwner) == r.Run+":"+r.Source
}

func (c client) rustFSCopyStopStep(ctx context.Context, cm object, r rustFSCopyRecord) error {
	if r.Phase != "source-stop-requested" {
		return errRustFSCopy
	}
	if err := c.verifyRustFSServicePaused(ctx, r); err != nil {
		return err
	}
	release, err := c.get(ctx, "helmrelease", rustFSNamespace, rustFSRelease, false)
	if err != nil || !rustFSOwnsRecordedPause(release, r) {
		return errors.Join(err, errRustFSCopy)
	}
	pod, err := c.get(ctx, "pod", rustFSNamespace, r.Original.Pod.Name, false)
	if err != nil || !rustFSOwnsCopyExitHold(pod, r) || rustFSOriginalContainer(pod, r.Original) == nil {
		return errors.Join(err, errRustFSCopy)
	}
	deployment, err := c.get(ctx, "deployment", rustFSNamespace, rustFSWorkload, false)
	if err != nil || benchmarkIdentity(deployment) != r.Original.Deployment {
		return errors.Join(err, errRustFSCopy)
	}
	if value(deployment, "spec", "replicas") != float64(0) ||
		value(pod, "metadata", "deletionTimestamp") == nil {
		policies, err := rustFSCopyPolicies(r)
		if err != nil {
			return err
		}
		proof, err := c.proveRustFSCopyFences(ctx, r, policies, pod)
		if err != nil {
			return err
		}
		if err := c.rebindRustFSCopyFences(ctx, r, policies, proof); err != nil {
			return err
		}
		if _, err := c.rustFSSelectBackup(ctx, r.Original.Claim, r.Backup, time.Now()); err != nil {
			return err
		}
		if err := sourceCurrent(ctx, c.run, r.AttemptSource); err != nil {
			return err
		}
		if value(deployment, "spec", "replicas") != float64(0) {
			if err := c.verifyRustFSClientRoutes(ctx, pod, false); err != nil {
				return err
			}
			edits, err := rustFSStopDeploymentChanges(deployment, r.Original, r.Run, r.Source)
			if err != nil {
				return err
			}
			return c.patch(ctx, "deployment", rustFSNamespace, deployment, edits...)
		}
		if text(deployment, "metadata", "annotations", rustFSCopyOwner) != r.Run+":"+r.Source ||
			!rustFSDataMount(valueObject(deployment, "spec", "template", "spec")) {
			return errRustFSCopy
		}
		pod, err = c.get(ctx, "pod", rustFSNamespace, r.Original.Pod.Name, false)
		if err != nil || !rustFSOwnsCopyExitHold(pod, r) || rustFSOriginalContainer(pod, r.Original) == nil ||
			value(pod, "metadata", "deletionTimestamp") != nil {
			return errors.Join(err, errRustFSCopy)
		}
		if err := c.verifyRustFSClientRoutes(ctx, pod, false); err != nil {
			return err
		}
		body, err := json.Marshal(rustFSCopyPodDeleteOptions(pod, rustFSCopyShutdownGrace))
		if err != nil {
			return err
		}
		path := "/api/v1/namespaces/" + rustFSNamespace + "/pods/" + r.Original.Pod.Name
		_, err = c.kubectl(ctx, body, "delete", "--raw="+path, "--filename=/dev/stdin")
		return err
	}
	if text(deployment, "metadata", "annotations", rustFSCopyOwner) != r.Run+":"+r.Source {
		return errRustFSCopy
	}
	var finished time.Time
	if err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		current, err := c.get(ctx, "pod", rustFSNamespace, r.Original.Pod.Name, false)
		if err != nil {
			return err
		}
		if !rustFSOwnsCopyExitHold(current, r) {
			return errors.Join(errReadinessTerminal, errRustFSCopy)
		}
		finished, err = rustFSCopyExitTime(current, r.Original, r.Run, r.Source, time.Unix(r.StopRequested, 0), time.Now())
		return err
	}); err != nil {
		return err
	}
	next := r
	next.Phase, next.Exited = "source-stopped", finished.Unix()
	return c.advanceRustFSCopy(ctx, cm, r, next)
}
