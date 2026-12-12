package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"time"
)

func rustFSCopyPolicies(r rustFSCopyRecord) ([]object, error) {
	shutdown, err := rustFSCopyShutdownFence(r.Original.Pod, r.Run)
	if err != nil {
		return nil, err
	}
	consumer, err := rustFSCopyConsumerFence(r)
	if err != nil {
		return nil, err
	}
	for _, policy := range []object{shutdown, consumer} {
		valueObject(policy, "metadata")["annotations"] = object{rustFSCopyOwner: r.Run + ":" + r.Source}
	}
	return []object{shutdown, consumer}, nil
}

func (c client) advanceRustFSCopyFence(ctx context.Context, cm object, r rustFSCopyRecord, policy object, shutdown bool) error {
	if r.Phase != "marker-observed" {
		return errRustFSCopy
	}
	receipt := r.ConsumerFence
	if shutdown {
		receipt = r.ShutdownFence
	}
	receipt, err := c.advanceRustFSFenceReceipt(ctx, r, policy, receipt)
	if err != nil {
		return err
	}
	next := r
	if shutdown {
		next.ShutdownFence = receipt
	} else {
		next.ConsumerFence = receipt
	}
	return c.advanceRustFSCopy(ctx, cm, r, next)
}

func (c client) advanceRustFSFenceReceipt(ctx context.Context, r rustFSCopyRecord, policy object, receipt benchmarkFenceReceipt) (benchmarkFenceReceipt, error) {
	var zero benchmarkFenceReceipt
	name := text(policy, "metadata", "name")
	owner := r.Run + ":" + r.Source
	current, err := c.get(ctx, reclaimPolicyKind, "", name, true)
	if err != nil {
		return zero, err
	}
	if receipt.PolicyUID == "" {
		if current != nil {
			return zero, errRustFSCopy
		}
		current, err = c.create(ctx, r.AttemptSource, policy)
		receipt.PolicyUID = text(current, "metadata", "uid")
		if err != nil || !matchesOwnedBenchmarkPolicy(current, policy, receipt.PolicyUID) ||
			text(current, "metadata", "annotations", rustFSCopyOwner) != owner {
			return zero, errors.Join(err, errRustFSCopy)
		}
	} else {
		if receipt.BindingUID != "" || !matchesOwnedBenchmarkPolicy(current, policy, receipt.PolicyUID) ||
			text(current, "metadata", "annotations", rustFSCopyOwner) != owner {
			return zero, errRustFSCopy
		}
		binding, err := c.get(ctx, reclaimBindingKind, "", name, true)
		if err != nil || binding != nil {
			return zero, errors.Join(err, errRustFSCopy)
		}
		desired := benchmarkDenyBinding(name, receipt.PolicyUID)
		valueObject(desired, "metadata")["annotations"] = object{rustFSCopyOwner: owner}
		binding, err = c.create(ctx, r.AttemptSource, desired)
		receipt.BindingUID = text(binding, "metadata", "uid")
		if err != nil || !matchesOwnedBenchmarkFence(current, binding, policy, receipt) ||
			text(binding, "metadata", "annotations", rustFSCopyOwner) != owner {
			return zero, errors.Join(err, errRustFSCopy)
		}
	}
	return receipt, nil
}

func (c client) proveRustFSCopyFences(ctx context.Context, r rustFSCopyRecord, policies []object, pod object) (nativeRestoreFenceProof, error) {
	roster, err := observeBenchmarkAPIServers(ctx, c)
	if err != nil {
		return nativeRestoreFenceProof{}, err
	}
	if len(policies) != 2 || !rustFSOwnsOriginalPod(pod, r.Original) ||
		value(pod, "metadata", "deletionTimestamp") != nil {
		return nativeRestoreFenceProof{}, errRustFSCopy
	}
	proof := nativeRestoreFenceProof{roster: roster, epochs: map[string]benchmarkAdmissionEpoch{}}
	receipts := [...]benchmarkFenceReceipt{r.ShutdownFence, r.ConsumerFence}
	for i, policy := range policies {
		var epoch benchmarkAdmissionEpoch
		if err := waitReadyWithin(ctx, 75*time.Second, func(ctx context.Context) error {
			var err error
			epoch, err = proveReferenceFenceForRoster(ctx, c, r.AttemptSource, r.Stage.AttemptRun, policy, receipts[i],
				roster, func(ctx context.Context, peer *http.Client, address *url.URL) error {
					if i == 0 {
						return probeRustFSShutdownAdmission(ctx, peer, address, r, pod, policy)
					}
					return probeRustFSConsumerAdmission(ctx, peer, address, r, policy)
				})
			return err
		}); err != nil {
			return nativeRestoreFenceProof{}, err
		}
		proof.epochs[text(policy, "metadata", "name")] = epoch
	}
	return proof, c.rebindRustFSCopyFences(ctx, r, policies, proof)
}

func (c client) rebindRustFSCopyFences(ctx context.Context, r rustFSCopyRecord, policies []object, proof nativeRestoreFenceProof) error {
	if len(policies) != 2 || len(proof.epochs) != 2 {
		return errRustFSCopy
	}
	receipts := [...]benchmarkFenceReceipt{r.ShutdownFence, r.ConsumerFence}
	for i, policy := range policies {
		name := text(policy, "metadata", "name")
		epoch, err := observeBenchmarkReferenceFence(ctx, c, policy, receipts[i])
		if err != nil || epoch != proof.epochs[name] {
			return errRustFSCopy
		}
	}
	return rebindBenchmarkAPIServers(ctx, c, proof.roster)
}

func rustFSCopyPodDeleteOptions(pod object, grace int) object {
	return object{"apiVersion": "v1", "kind": "DeleteOptions", "gracePeriodSeconds": grace,
		"preconditions": object{"uid": text(pod, "metadata", "uid"), "resourceVersion": text(pod, "metadata", "resourceVersion")}}
}

func probeRustFSShutdownAdmission(ctx context.Context, peer *http.Client, address *url.URL,
	r rustFSCopyRecord, pod, policy object) error {
	path := "/api/v1/namespaces/" + rustFSNamespace + "/pods/" + r.Original.Pod.Name
	name := text(policy, "metadata", "name")
	ordinary := rustFSCopyPodDeleteOptions(pod, 30)
	code, raw, err := benchmarkAdmissionRequest(ctx, peer, address, path, http.MethodDelete, "application/json", ordinary)
	if err != nil || !benchmarkDenialMatches(code, raw, "", "pods", r.Original.Pod.Name, name, name, rustFSCopyShutdownMessage) {
		return nativeReclaimProbeFailure("RustFS ordinary writer deletion", code)
	}
	longer := rustFSCopyPodDeleteOptions(pod, rustFSCopyShutdownGrace)
	code, raw, err = benchmarkAdmissionRequest(ctx, peer, address, path, http.MethodDelete, "application/json", longer)
	var observed object
	if err != nil || code != http.StatusOK && code != http.StatusAccepted || json.Unmarshal(raw, &observed) != nil ||
		benchmarkIdentity(observed) != r.Original.Pod ||
		value(observed, "metadata", "deletionGracePeriodSeconds") != float64(rustFSCopyShutdownGrace) {
		return nativeReclaimProbeFailure("RustFS bounded writer shutdown", code)
	}
	return nil
}

func probeRustFSConsumerAdmission(ctx context.Context, peer *http.Client, address *url.URL, r rustFSCopyRecord, policy object) error {
	path := "/api/v1/namespaces/" + rustFSNamespace + "/pods"
	name := text(policy, "metadata", "name")
	for _, claim := range []string{r.Original.Claim.Name, r.Stage.Claim.Name} {
		foreign := keeperPodProbe(claim)
		probe := "lh-rustfs-consumer-probe-" + r.Run
		foreign["metadata"] = object{"name": probe, "namespace": rustFSNamespace}
		code, raw, err := benchmarkAdmissionRequest(ctx, peer, address, path, http.MethodPost, "application/json", foreign)
		if err != nil || !benchmarkDenialMatches(code, raw, "", "pods", probe, name, name, rustFSCopyConsumerMessage) {
			return nativeReclaimProbeFailure("RustFS foreign claim consumer", code)
		}
	}
	wanted, err := rustFSCopyPod(r.Stage, r.Run, r.Source)
	if err != nil {
		return err
	}
	code, raw, err := benchmarkAdmissionRequest(ctx, peer, address, path, http.MethodPost, "application/json", wanted)
	var observed object
	if err != nil || code != http.StatusCreated || json.Unmarshal(raw, &observed) != nil ||
		!matchStorageCopyVolumePodShape(observed, wanted, rustFSNamespace, rustFSCopyOwner) {
		return nativeReclaimProbeFailure("RustFS owned copy consumer", code)
	}
	return nil
}
