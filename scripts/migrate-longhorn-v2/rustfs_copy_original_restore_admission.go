package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"time"
)

const rustFSOriginalRestoreFenceMessage = "Only the owned RustFS ReplicaSet may restore the retained original claim."

func rustFSOriginalRestoreFence(r rustFSCopyRecord) object {
	return rustFSOwnedWriterFence(r, r.Restore.ReplicaSet, r.Original.Claim.Name, rustFSOriginalRestoreOwner,
		"lh-rustfs-original-writer-"+r.Run, rustFSOriginalRestoreFenceMessage)
}

func (c client) startRustFSOriginalRestore(ctx context.Context, r rustFSCopyRecord, dep, policy object) error {
	if err := c.verifyRustFSReplicaSetControllerMode(ctx); err != nil {
		return err
	}
	prior, err := rustFSCopyPolicies(r)
	if err != nil {
		return err
	}
	copyActive, err := c.rustFSRestoreFenceActive(ctx, r, prior[1], r.ConsumerFence)
	if err != nil {
		return err
	}
	probe, err := rustFSCopyPod(r.Stage, r.Run, r.Source)
	if err != nil {
		return err
	}
	var v2Policy object
	if r.ActivationReplicaSet != (benchmarkResource{}) {
		v2Policy, err = rustFSActivationFence(r)
		if err != nil {
			return err
		}
		v2Active, err := c.rustFSRestoreFenceActive(ctx, r, v2Policy, r.ActivationFence)
		if err != nil {
			return err
		}
		if v2Active {
			if copyActive {
				if err := c.removeRustFSCopyFence(ctx, r, v2Policy, r.ActivationFence); err != nil {
					return err
				}
			} else {
				probe = rustFSActivationProbePod(r)
			}
		}
	}
	if err := c.proveRustFSOriginalAdmission(ctx, r, policy, probe, false); err != nil {
		return err
	}
	if v2Policy != nil {
		if err := c.removeRustFSCopyFence(ctx, r, v2Policy, r.ActivationFence); err != nil {
			return err
		}
	}
	if err := c.removeRustFSCopyFence(ctx, r, prior[1], r.ConsumerFence); err != nil {
		return err
	}
	if err := c.proveRustFSOriginalAdmission(ctx, r, policy, probe, true); err != nil {
		return err
	}
	if err := c.verifyRustFSActivationStorageDetached(ctx, r); err != nil {
		return err
	}
	if err := c.verifyRustFSServicePaused(ctx, r); err != nil {
		return err
	}
	rs, err := c.findRustFSOriginalRestoreReplicaSet(ctx, dep, r)
	if err != nil || benchmarkIdentity(rs) != r.Restore.ReplicaSet {
		return errors.Join(err, errRustFSCopy)
	}
	changes, err := rustFSStartDeploymentChanges(dep, rs)
	if err != nil || c.verifyRustFSCopyCustody(ctx, r) != nil {
		return errors.Join(err, errRustFSCopy)
	}
	if _, err := observeBenchmarkReferenceFence(ctx, c, policy, r.Restore.Fence); err != nil {
		return err
	}
	return c.patch(ctx, "deployment", rustFSNamespace, dep, changes...)
}

func (c client) rustFSRestoreFenceActive(ctx context.Context, r rustFSCopyRecord, desired object, receipt benchmarkFenceReceipt) (bool, error) {
	policy, binding, err := c.readRustFSFence(ctx, text(desired, "metadata", "name"))
	if err != nil {
		return false, err
	}
	observed, err := rustFSObservedFence(r, desired, receipt, policy, binding, r.Phase == "activation-requested")
	return observed.BindingUID != "", err
}

func (c client) proveRustFSOriginalAdmission(ctx context.Context, r rustFSCopyRecord, policy, refused object, allowWriter bool) error {
	return waitReadyWithin(ctx, 75*time.Second, func(ctx context.Context) error {
		return proveReferenceFenceOnServingAPIs(ctx, c, r.AttemptSource, r.Stage.AttemptRun, policy, r.Restore.Fence,
			func(ctx context.Context, peer *http.Client, address *url.URL) error {
				return probeRustFSOriginalAdmission(ctx, peer, address, r, policy, refused, allowWriter)
			})
	})
}

func probeRustFSOriginalAdmission(ctx context.Context, peer *http.Client, address *url.URL,
	r rustFSCopyRecord, policy, refused object, allowWriter bool) error {
	path := "/api/v1/namespaces/" + rustFSNamespace + "/pods"
	name := text(policy, "metadata", "name")
	code, raw, err := benchmarkAdmissionRequest(ctx, peer, address, path, http.MethodPost, "application/json", refused)
	if err != nil || !benchmarkDenialMatches(code, raw, "", "pods", text(refused, "metadata", "name"), name, name, rustFSOriginalRestoreFenceMessage) {
		return nativeReclaimProbeFailure("RustFS obsolete writer during original recovery", code)
	}
	if !allowWriter {
		return nil
	}
	pod := rustFSWriterProbePod(r, r.Restore.ReplicaSet, r.Original.Claim.Name, rustFSOriginalRestoreOwner)
	code, raw, err = benchmarkAdmissionRequest(ctx, peer, address, path, http.MethodPost, "application/json", pod)
	var readback object
	if err != nil || code != http.StatusCreated || json.Unmarshal(raw, &readback) != nil ||
		text(readback, "metadata", "name") != text(pod, "metadata", "name") ||
		text(readback, "metadata", "namespace") != rustFSNamespace || !rustFSDataMount(valueObject(readback, "spec")) {
		return nativeReclaimProbeFailure("RustFS owned original restoration writer", code)
	}
	return nil
}
