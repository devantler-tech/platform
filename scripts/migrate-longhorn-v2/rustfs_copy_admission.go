package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"time"
)

const (
	rustFSShutdownPolicy = iota
	rustFSConsumerPolicy
	rustFSVolumePolicy
	rustFSHelmPolicy
)

func (r rustFSCopyRecord) stopFenceReceipts() [4]benchmarkFenceReceipt {
	return [4]benchmarkFenceReceipt{r.ShutdownFence, r.ConsumerFence, r.PVFence, r.HelmFence}
}

func rustFSCopyPolicies(r rustFSCopyRecord) ([]object, error) {
	shutdown, err := rustFSCopyShutdownFence(r.Original.Pod, r.Run)
	if err != nil {
		return nil, err
	}
	consumer, err := rustFSCopyConsumerFence(r)
	if err != nil {
		return nil, err
	}
	policies := []object{shutdown, consumer, rustFSVolumeAliasFence(r), rustFSHelmProgressFence(r)}
	for _, policy := range policies {
		valueObject(policy, "metadata")["annotations"] = object{rustFSCopyOwner: r.Run + ":" + r.Source}
	}
	return policies, nil
}

func (c client) advanceRustFSCopyFence(ctx context.Context, cm object, r rustFSCopyRecord, policy object, index int) error {
	if r.Phase != "marker-observed" || index < rustFSShutdownPolicy || index > rustFSHelmPolicy {
		return errRustFSCopy
	}
	receipt, err := c.advanceRustFSFenceReceipt(ctx, r, policy, r.stopFenceReceipts()[index])
	if err != nil {
		return err
	}
	next := r
	switch index {
	case rustFSShutdownPolicy:
		next.ShutdownFence = receipt
	case rustFSConsumerPolicy:
		next.ConsumerFence = receipt
	case rustFSVolumePolicy:
		next.PVFence = receipt
	case rustFSHelmPolicy:
		next.HelmFence = receipt
	}
	return c.advanceRustFSCopy(ctx, cm, r, next)
}

func (c client) advanceRustFSFenceReceipt(ctx context.Context, r rustFSCopyRecord, policy object, receipt benchmarkFenceReceipt) (benchmarkFenceReceipt, error) {
	var zero benchmarkFenceReceipt
	name := text(policy, "metadata", "name")
	current, binding, err := c.readRustFSFence(ctx, name)
	if err != nil {
		return zero, err
	}
	if receipt.PolicyUID == "" {
		if binding != nil {
			return zero, errRustFSCopy
		}
		if current == nil {
			current, err = c.create(ctx, r.AttemptSource, policy)
			if err != nil || current == nil {
				return zero, errors.Join(err, errRustFSCopy)
			}
		}
		return rustFSObservedFence(r, policy, receipt, current, nil, true)
	}
	if receipt.BindingUID != "" || current == nil {
		return zero, errRustFSCopy
	}
	if _, err := rustFSObservedFence(r, policy, receipt, current, binding, false); err != nil {
		return zero, err
	}
	if binding == nil {
		desired := benchmarkDenyBinding(name, receipt.PolicyUID)
		valueObject(desired, "metadata")["annotations"] = object{rustFSCopyOwner: r.Run + ":" + r.Source}
		binding, err = c.create(ctx, r.AttemptSource, desired)
		if err != nil || binding == nil {
			return zero, errors.Join(err, errRustFSCopy)
		}
	}
	return rustFSObservedFence(r, policy, receipt, current, binding, false)
}

func (c client) readRustFSFence(ctx context.Context, name string) (object, object, error) {
	policy, err := c.get(ctx, reclaimPolicyKind, "", name, true)
	if err != nil {
		return nil, nil, err
	}
	binding, err := c.get(ctx, reclaimBindingKind, "", name, true)
	return policy, binding, err
}

// Each fence role has a durable journal phase before its first create. A
// missing response can be reconciled only against that role's exact desired
// object, ownership marker and, for bindings, the policy UID already saved.
func rustFSObservedFence(r rustFSCopyRecord, desired object, rcp benchmarkFenceReceipt, policy, binding object, allowUnrecordedPolicy bool) (benchmarkFenceReceipt, error) {
	var zero benchmarkFenceReceipt
	if policy == nil {
		if binding != nil {
			return zero, errRustFSCopy
		}
		return zero, nil
	}
	owner := r.Run + ":" + r.Source
	if rcp.PolicyUID == "" {
		if !allowUnrecordedPolicy || binding != nil {
			return zero, errRustFSCopy
		}
		rcp.PolicyUID = text(policy, "metadata", "uid")
	}
	if !isolationUID.MatchString(rcp.PolicyUID) || !matchesOwnedBenchmarkPolicy(policy, desired, rcp.PolicyUID) ||
		text(policy, "metadata", "annotations", rustFSCopyOwner) != owner {
		return zero, errRustFSCopy
	}
	if binding == nil {
		return benchmarkFenceReceipt{PolicyUID: rcp.PolicyUID}, nil
	}
	if rcp.BindingUID == "" {
		rcp.BindingUID = text(binding, "metadata", "uid")
	}
	if !isolationUID.MatchString(rcp.BindingUID) || !matchesOwnedBenchmarkFence(policy, binding, desired, rcp) ||
		text(binding, "metadata", "annotations", rustFSCopyOwner) != owner {
		return zero, errRustFSCopy
	}
	return rcp, nil
}

func (c client) proveRustFSCopyFences(ctx context.Context, r rustFSCopyRecord, policies []object, pod object) (nativeRestoreFenceProof, error) {
	roster, err := observeBenchmarkAPIServers(ctx, c)
	if err != nil {
		return nativeRestoreFenceProof{}, err
	}
	receipts := r.stopFenceReceipts()
	if len(policies) != len(receipts) || !rustFSOwnsOriginalPod(pod, r.Original) ||
		value(pod, "metadata", "deletionTimestamp") != nil {
		return nativeRestoreFenceProof{}, errRustFSCopy
	}
	proof := nativeRestoreFenceProof{roster: roster, epochs: map[string]benchmarkAdmissionEpoch{}}
	for i, policy := range policies {
		var epoch benchmarkAdmissionEpoch
		if err := waitReadyWithin(ctx, 75*time.Second, func(ctx context.Context) error {
			live := pod
			if i == 0 {
				var err error
				live, err = c.get(ctx, "pod", rustFSNamespace, r.Original.Pod.Name, false)
				if err != nil {
					return err
				}
				if !rustFSOwnsOriginalPod(live, r.Original) || rustFSOriginalContainer(live, r.Original) == nil ||
					value(live, "metadata", "deletionTimestamp") != nil {
					return errors.Join(errReadinessTerminal, errRustFSCopy)
				}
			}
			var err error
			epoch, err = proveReferenceFenceForRoster(ctx, c, r.AttemptSource, r.Stage.AttemptRun, policy, receipts[i],
				roster, func(ctx context.Context, peer *http.Client, address *url.URL) error {
					switch i {
					case rustFSShutdownPolicy:
						return probeRustFSShutdownAdmission(ctx, peer, address, r, live, policy)
					case rustFSVolumePolicy:
						return probeRustFSVolumeFence(ctx, peer, address, r, policy)
					case rustFSHelmPolicy:
						release, err := c.get(ctx, "helmrelease", rustFSNamespace, rustFSRelease, false)
						if err != nil {
							return err
						}
						return probeRustFSHelmProgress(ctx, peer, address, r, release, policy)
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
	receipts := r.stopFenceReceipts()
	if len(policies) != len(receipts) || len(proof.epochs) != len(receipts) {
		return errRustFSCopy
	}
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
	ordinary["dryRun"] = []string{"All"}
	code, raw, err := benchmarkAdmissionRequest(ctx, peer, address, path, http.MethodDelete, "application/json", ordinary)
	if err != nil || !benchmarkDenialMatches(code, raw, "", "pods", r.Original.Pod.Name, name, name, rustFSCopyShutdownMessage) {
		return nativeReclaimProbeFailure("RustFS ordinary writer deletion", code)
	}
	longer := rustFSCopyPodDeleteOptions(pod, rustFSCopyShutdownGrace)
	longer["dryRun"] = []string{"All"}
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
	wanted, err := rustFSDataCopyPod(r)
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
