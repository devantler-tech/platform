package main

import (
	"context"
	"errors"
	"slices"
	"time"
)

func (c client) rustFSCopySourceStopped(ctx context.Context, cm object, r rustFSCopyRecord) error {
	if r.Phase != "source-stopped" {
		return errRustFSCopy
	}
	release, err := c.get(ctx, "helmrelease", rustFSNamespace, rustFSRelease, false)
	if err != nil || !rustFSOwnsRecordedPause(release, r) {
		return errors.Join(err, errRustFSCopy)
	}
	deployment, err := c.get(ctx, "deployment", rustFSNamespace, rustFSWorkload, false)
	if err != nil || benchmarkIdentity(deployment) != r.Original.Deployment ||
		value(deployment, "spec", "replicas") != float64(0) ||
		text(deployment, "metadata", "annotations", rustFSCopyOwner) != r.Run+":"+r.Source ||
		!rustFSDataMount(valueObject(deployment, "spec", "template", "spec")) {
		return errors.Join(err, errRustFSCopy)
	}
	policies, err := rustFSCopyPolicies(r)
	if err != nil {
		return err
	}
	if _, err := observeBenchmarkReferenceFence(ctx, c, policies[1], r.ConsumerFence); err != nil {
		return err
	}
	pod, err := c.get(ctx, "pod", rustFSNamespace, r.Original.Pod.Name, true)
	if err != nil {
		return err
	}
	if pod != nil {
		exited, err := rustFSCopyExitTime(pod, r.Original, r.Run, r.Source, time.Unix(r.StopRequested, 0), time.Now())
		if err != nil || exited.Unix() != r.Exited {
			return errors.Join(err, errRustFSCopy)
		}
	}
	if err := c.removeRustFSCopyFence(ctx, r, policies[0], r.ShutdownFence); err != nil {
		return err
	}
	if pod != nil {
		fresh, err := c.get(ctx, "pod", rustFSNamespace, r.Original.Pod.Name, false)
		if err != nil {
			return err
		}
		exited, err := rustFSCopyExitTime(fresh, r.Original, r.Run, r.Source, time.Unix(r.StopRequested, 0), time.Now())
		if err != nil || exited.Unix() != r.Exited {
			return errors.Join(err, errRustFSCopy)
		}
		finalizers, _ := value(fresh, "metadata", "finalizers").([]any)
		index := slices.Index(finalizers, any(rustFSCopyExitHold))
		if index < 0 || sourceCurrent(ctx, c.run, r.AttemptSource) != nil {
			return errRustFSCopy
		}
		if err := c.patch(ctx, "pod", rustFSNamespace, fresh,
			object{"op": "test", "path": "/metadata/finalizers", "value": finalizers},
			object{"op": "replace", "path": "/metadata/finalizers", "value": slices.Delete(slices.Clone(finalizers), index, index+1)},
			object{"op": "remove", "path": "/metadata/annotations/storage.platform.devantler.tech~1rustfs-copy-owner"}); err != nil {
			return err
		}
	}
	if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		if err := c.verifyRustFSCopyPaused(ctx, r); err != nil {
			return err
		}
		if err := c.verifyRustFSCopyNoReadyEndpoint(ctx); err != nil {
			return err
		}
		if err := c.verifyRustFSOriginalDetached(ctx, r.Stage); err != nil {
			return err
		}
		return c.verifyRustFSStageDetached(ctx, r.Stage)
	}); err != nil {
		return err
	}
	next := r
	next.Phase = "copy-requested"
	return c.advanceRustFSCopy(ctx, cm, r, next)
}

func (c client) verifyRustFSCopyNoReadyEndpoint(ctx context.Context) error {
	endpoints, err := c.list(ctx, "endpointslices.discovery.k8s.io", rustFSNamespace)
	if err != nil {
		return err
	}
	for _, slice := range endpoints {
		if text(slice, "metadata", "labels", "kubernetes.io/service-name") != rustFSWorkload {
			continue
		}
		entries, ok := value(slice, "endpoints").([]any)
		if !ok {
			return errRustFSCopy
		}
		for _, raw := range entries {
			endpoint, valid := raw.(object)
			if !valid || value(endpoint, "conditions", "ready") != false || value(endpoint, "conditions", "serving") == true {
				return errRustFSCopy
			}
		}
	}
	return nil
}

func (c client) removeRustFSCopyFence(ctx context.Context, r rustFSCopyRecord, desired object, receipt benchmarkFenceReceipt) error {
	name := text(desired, "metadata", "name")
	owner := r.Run + ":" + r.Source
	policy, err := c.get(ctx, reclaimPolicyKind, "", name, true)
	if err != nil {
		return err
	}
	binding, err := c.get(ctx, reclaimBindingKind, "", name, true)
	if err != nil {
		return err
	}
	if policy == nil && binding == nil {
		return nil
	}
	if !matchesOwnedBenchmarkPolicy(policy, desired, receipt.PolicyUID) ||
		text(policy, "metadata", "annotations", rustFSCopyOwner) != owner {
		return errRustFSCopy
	}
	if binding != nil {
		if !matchesOwnedBenchmarkFence(policy, binding, desired, receipt) ||
			text(binding, "metadata", "annotations", rustFSCopyOwner) != owner {
			return errRustFSCopy
		}
		if err := removeScratch(ctx, c, r.AttemptSource, reclaimBindingKind, "",
			keeperPolicyAPI+"validatingadmissionpolicybindings/"+name, binding); err != nil {
			return err
		}
	}
	return removeScratch(ctx, c, r.AttemptSource, reclaimPolicyKind, "",
		keeperPolicyAPI+"validatingadmissionpolicies/"+name, policy)
}
