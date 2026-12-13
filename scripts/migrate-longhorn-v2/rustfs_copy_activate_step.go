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
	desired, err := rustFSDataCopyPod(r)
	if err != nil {
		return err
	}
	pod, err := c.readRustFSDataCopy(ctx, r, desired)
	if err != nil {
		return err
	}
	if pod != nil {
		// The receipt already binds this Pod's successful exit and checksum.
		if err := c.removeRustFSObservedWorkload(ctx, r.AttemptSource, pod); err != nil {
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
	if value(deployment, "spec", "replicas") == float64(0) {
		selected, err := c.findRustFSActivationReplicaSet(ctx, deployment, r)
		if err != nil {
			return err
		}
		if r.ActivationReplacement != (benchmarkResource{}) || benchmarkIdentity(selected) != r.ActivationReplicaSet {
			return c.rebindRustFSActivationReplicaSet(ctx, cm, r, deployment, selected, policy)
		}
		edits, err := c.prepareRustFSV2Scale(ctx, r, deployment, policy)
		if err != nil {
			return err
		}
		if r.Phase == "activation-requested" {
			next := r
			next.Phase = "v2-start-requested"
			return c.advanceRustFSCopy(ctx, cm, r, next)
		}
		return c.patch(ctx, "deployment", rustFSNamespace, deployment, edits...)
	}
	if r.Phase != "v2-start-requested" || r.ActivationReplacement != (benchmarkResource{}) {
		return errRustFSCopy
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

func (c client) prepareRustFSV2Scale(ctx context.Context, r rustFSCopyRecord, deployment, policy object) ([]object, error) {
	if err := c.verifyRustFSReplicaSetControllerMode(ctx); err != nil {
		return nil, err
	}
	prior, err := rustFSCopyPolicies(r)
	if err != nil {
		return nil, err
	}
	active, err := c.rustFSRestoreFenceActive(ctx, r, prior[1], r.ConsumerFence)
	if err != nil {
		return nil, err
	}
	if active {
		if err := c.proveRustFSActivationAdmission(ctx, r, policy, false); err != nil {
			return nil, err
		}
		if err := c.removeRustFSCopyFence(ctx, r, prior[1], r.ConsumerFence); err != nil {
			return nil, err
		}
	}
	if err := c.proveRustFSActivationAdmission(ctx, r, policy, true); err != nil {
		return nil, err
	}
	if err := c.verifyRustFSActivationStorageDetached(ctx, r); err != nil {
		return nil, err
	}
	replicaSet, err := c.findRustFSActivationReplicaSet(ctx, deployment, r)
	if err != nil || benchmarkIdentity(replicaSet) != r.ActivationReplicaSet {
		return nil, errors.Join(err, errRustFSCopy)
	}
	changes, err := rustFSStartV2DeploymentChanges(deployment, replicaSet, r)
	if err != nil || c.verifyRustFSCopyCustody(ctx, r) != nil {
		return nil, errors.Join(err, errRustFSCopy)
	}
	if _, err := observeBenchmarkReferenceFence(ctx, c, policy, r.ActivationFence); err != nil {
		return nil, err
	}
	return changes, nil
}

func (c client) proveRustFSActivationAdmission(ctx context.Context, r rustFSCopyRecord, policy object, allowWriter bool) error {
	return waitReadyWithin(ctx, 75*time.Second, func(ctx context.Context) error {
		return proveReferenceFenceOnServingAPIs(ctx, c, r.AttemptSource, r.Stage.AttemptRun, policy, r.ActivationFence,
			func(ctx context.Context, peer *http.Client, address *url.URL) error {
				return probeRustFSActivationAdmission(ctx, peer, address, r, policy, allowWriter)
			})
	})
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
		serving, err = c.proveRustFSV2Serving(ctx, r, storage)
		return err
	}); err != nil {
		return err
	}
	next := r
	next.Phase, next.ServingPod = "v2-verified", serving.Pod
	next.ServingContainer, next.V2ObjectWitness = serving.Process.Container, serving.Witness
	return c.advanceRustFSCopy(ctx, cm, r, next)
}

func (c client) exposeRustFSVerifiedV2(ctx context.Context, cm object, r rustFSCopyRecord) error {
	if r.Phase != "v2-verified" || r.ServingPod == (benchmarkResource{}) || c.verifyRustFSCopyCustody(ctx, r) != nil {
		return errRustFSCopy
	}
	retained := rustFSRetainedClaimFence(r)
	if _, err := observeBenchmarkReferenceFence(ctx, c, rustFSVolumeAliasFence(r), r.PVFence); err != nil {
		return err
	}
	if r.RetainedClaimFence.BindingUID == "" {
		receipt, err := c.advanceRustFSFenceReceipt(ctx, r, retained, r.RetainedClaimFence)
		if err != nil {
			return err
		}
		next := r
		next.RetainedClaimFence = receipt
		return c.advanceRustFSCopy(ctx, cm, r, next)
	}
	if err := waitReadyWithin(ctx, 75*time.Second, func(ctx context.Context) error {
		return c.proveRustFSRetainedClaimFence(ctx, r, retained, r.AttemptSource)
	}); err != nil {
		return err
	}
	activation := temporaryV2Activation{c: c, source: r.AttemptSource, owner: r.AttemptRun, pools: c.inventoryPools}
	storage, err := activation.observeRecoveryStorage(ctx, nil)
	if err != nil {
		return err
	}
	writerFence, err := rustFSActivationFence(r)
	if err != nil {
		return err
	}
	if err := c.removeRustFSCopyFence(ctx, r, writerFence, r.ActivationFence); err != nil {
		return err
	}
	_, paused, err := c.observeRustFSService(ctx, r)
	if err != nil {
		return err
	}
	if paused {
		var verified rustFSV2Serving
		if err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
			var err error
			verified, err = c.proveRustFSV2Serving(ctx, r, storage)
			return err
		}); err != nil {
			return err
		}
		if !r.witnessedV2Process(verified) || verified.Witness != r.V2ObjectWitness {
			next := r
			next.ServingPod = verified.Pod
			next.ServingContainer, next.V2ObjectWitness = verified.Process.Container, verified.Witness
			return c.advanceRustFSCopy(ctx, cm, r, next)
		}
		if err := c.openRustFSServiceToVerifiedV2(ctx, r); err != nil {
			return err
		}
	}
	if err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		return c.verifyRustFSExposedV2(ctx, r, storage, matchesRustFSStageClaim)
	}); err != nil {
		if errors.Is(err, errRustFSV2ProcessChanged) {
			// A container can restart while the Service patch is in flight.
			// Restore the hold before recording any new process witness.
			_, holdErr := c.pauseRustFSService(ctx, r)
			return holdErr
		}
		return err
	}
	if err := c.removeRustFSCopyFence(ctx, r, rustFSHelmProgressFence(r), r.HelmFence); err != nil {
		return err
	}
	next := r
	next.Phase = "serving-v2"
	return c.advanceRustFSCopy(ctx, cm, r, next)
}
