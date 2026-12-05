package main

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"
)

func (c client) retireRustFSCopyWorker(ctx context.Context, cm object, r rustFSCopyRecord) error {
	if r.Phase != "copy-verified" || c.verifyRustFSCopyPaused(ctx, r) != nil {
		return errRustFSCopy
	}
	pod, err := c.get(ctx, "pod", rustFSNamespace, r.Copy.Name, true)
	if err != nil {
		return err
	}
	if pod != nil {
		desired, err := rustFSCopyPod(r.Stage, r.Run, r.Source)
		if err != nil {
			return err
		}
		checked, raw, err := c.awaitRustFSCopyWorkload(ctx, desired, r.Copy, "copy", 30*time.Second)
		digest, decodeErr := rustFSCopyDigest(raw)
		if err != nil || decodeErr != nil || digest != r.Digest || benchmarkIdentity(checked) != r.Copy {
			return errors.Join(err, decodeErr, errRustFSCopy)
		}
		if err := removeScratch(ctx, c, r.AttemptSource, "pod", rustFSNamespace,
			"/api/v1/namespaces/"+rustFSNamespace+"/pods/"+r.Copy.Name, checked); err != nil {
			return err
		}
	}
	if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		return c.verifyRustFSActivationStorageDetached(ctx, r)
	}); err != nil {
		return err
	}
	next := r
	next.Phase = "activation-requested"
	return c.advanceRustFSCopy(ctx, cm, r, next)
}

func (c client) verifyRustFSActivationStorageDetached(ctx context.Context, r rustFSCopyRecord) error {
	if err := c.verifyRustFSCopyNoReadyEndpoint(ctx); err != nil {
		return err
	}
	if err := c.verifyRustFSOriginalDetached(ctx, r.Stage); err != nil {
		return err
	}
	return c.verifyRustFSStageDetached(ctx, r.Stage)
}

func (c client) findRustFSActivationReplicaSet(ctx context.Context, deployment object, r rustFSCopyRecord) (object, error) {
	return c.findRustFSStoppedReplicaSet(ctx, deployment, func(rs object) bool {
		return rustFSActivationReplicaSet(rs, deployment, r)
	})
}

func (c client) findRustFSStoppedReplicaSet(ctx context.Context, deployment object, match func(object) bool) (object, error) {
	sets, err := c.list(ctx, "replicasets", rustFSNamespace)
	if err != nil {
		return nil, err
	}
	var selected object
	for _, current := range sets {
		if !cnpgOperatorOwner(current, "Deployment", deployment) {
			continue
		}
		if !absentOrZero(value(current, "spec", "replicas")) ||
			!absentOrZero(value(current, "status", "replicas")) ||
			!absentOrZero(value(current, "status", "terminatingReplicas")) {
			return nil, errRustFSCopy
		}
		if match(current) {
			if selected != nil {
				return nil, errRustFSCopy
			}
			selected = current
		}
	}
	return selected, nil
}

func (c client) rustFSCopyActivationStep(ctx context.Context, cm object, r rustFSCopyRecord) error {
	if (r.Phase != "activation-requested" && r.Phase != "v2-start-requested") || c.verifyRustFSCopyCustody(ctx, r) != nil {
		return errRustFSCopy
	}
	deployment, err := c.get(ctx, "deployment", rustFSNamespace, rustFSWorkload, false)
	if err != nil || benchmarkIdentity(deployment) != r.Original.Deployment {
		return errors.Join(err, errRustFSCopy)
	}
	if r.ActivationReplicaSet == (benchmarkResource{}) {
		return c.prepareRustFSV2ReplicaSet(ctx, cm, r, deployment)
	}
	if !rustFSActivationTemplate(deployment, r) {
		return errRustFSCopy
	}
	policy, err := rustFSActivationFence(r)
	if err != nil {
		return err
	}
	if r.ActivationFence.BindingUID == "" {
		receipt, err := c.advanceRustFSFenceReceipt(ctx, r, policy, r.ActivationFence)
		if err != nil {
			return err
		}
		next := r
		next.ActivationFence = receipt
		return c.advanceRustFSCopy(ctx, cm, r, next)
	}
	if r.Phase == "activation-requested" {
		if value(deployment, "spec", "replicas") != float64(0) {
			return errRustFSCopy
		}
		next := r
		next.Phase = "v2-start-requested"
		return c.advanceRustFSCopy(ctx, cm, r, next)
	}
	if value(deployment, "spec", "replicas") == float64(0) {
		return c.startRustFSV2Replica(ctx, r, deployment, policy)
	}
	return c.finishRustFSV2Replica(ctx, cm, r, policy)
}

func (c client) prepareRustFSV2ReplicaSet(ctx context.Context, cm object, r rustFSCopyRecord, deployment object) error {
	if err := c.verifyRustFSActivationStorageDetached(ctx, r); err != nil {
		return err
	}
	policies, err := rustFSCopyPolicies(r)
	if err != nil {
		return err
	}
	if _, err := observeBenchmarkReferenceFence(ctx, c, policies[1], r.ConsumerFence); err != nil {
		return err
	}
	if !rustFSActivationTemplate(deployment, r) {
		changes, err := rustFSRepointDeploymentChanges(deployment, r)
		if err != nil {
			return err
		}
		return c.patch(ctx, "deployment", rustFSNamespace, deployment, changes...)
	}
	var selected object
	if err := waitReadyWithin(ctx, 2*time.Minute, func(ctx context.Context) error {
		var err error
		selected, err = c.findRustFSActivationReplicaSet(ctx, deployment, r)
		if err != nil || selected == nil {
			return errors.Join(err, errRustFSCopy)
		}
		return nil
	}); err != nil {
		return err
	}
	next := r
	next.ActivationReplicaSet = benchmarkIdentity(selected)
	return c.advanceRustFSCopy(ctx, cm, r, next)
}

func (c client) startRustFSV2Replica(ctx context.Context, r rustFSCopyRecord, deployment, policy object) error {
	for _, allowWriter := range []bool{false, true} {
		if allowWriter {
			prior, err := rustFSCopyPolicies(r)
			if err != nil {
				return err
			}
			if err := c.removeRustFSCopyFence(ctx, r, prior[1], r.ConsumerFence); err != nil {
				return err
			}
		}
		if err := waitReadyWithin(ctx, 75*time.Second, func(ctx context.Context) error {
			return proveReferenceFenceOnServingAPIs(ctx, c, r.AttemptSource, r.Stage.AttemptRun, policy, r.ActivationFence,
				func(ctx context.Context, peer *http.Client, address *url.URL) error {
					return probeRustFSActivationAdmission(ctx, peer, address, r, policy, allowWriter)
				})
		}); err != nil {
			return err
		}
	}
	if err := c.verifyRustFSActivationStorageDetached(ctx, r); err != nil {
		return err
	}
	replicaSet, err := c.findRustFSActivationReplicaSet(ctx, deployment, r)
	if err != nil || benchmarkIdentity(replicaSet) != r.ActivationReplicaSet {
		return errors.Join(err, errRustFSCopy)
	}
	changes, err := rustFSStartV2DeploymentChanges(deployment, replicaSet, r)
	if err != nil || c.verifyRustFSCopyCustody(ctx, r) != nil {
		return errors.Join(err, errRustFSCopy)
	}
	if _, err := observeBenchmarkReferenceFence(ctx, c, policy, r.ActivationFence); err != nil {
		return err
	}
	return c.patch(ctx, "deployment", rustFSNamespace, deployment, changes...)
}

func (c client) finishRustFSV2Replica(ctx context.Context, cm object, r rustFSCopyRecord, policy object) error {
	activation := temporaryV2Activation{c: c, source: r.AttemptSource, owner: r.AttemptRun, pools: c.inventoryPools}
	storage, err := activation.observeRecoveryStorage(ctx, nil)
	if err != nil {
		return err
	}
	var serving rustFSV2Serving
	if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		if _, err := observeBenchmarkReferenceFence(ctx, c, policy, r.ActivationFence); err != nil {
			return err
		}
		var err error
		serving, err = c.proveRustFSV2Serving(ctx, r, storage.Disks)
		return err
	}); err != nil {
		return err
	}
	next := r
	next.Phase, next.ServingPod = "serving-v2", serving.Pod
	return c.advanceRustFSCopy(ctx, cm, r, next)
}
