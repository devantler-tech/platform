package main

import (
	"context"
	"errors"
	"reflect"
)

func isCorootClickHouseAssetPhase(phase string) bool {
	switch phase {
	case "pod-policy-created", "pod-binding-created", "claim-policy-created", "claim-binding-created",
		"copy-isolation-created", "copy-gate-created", "copy-pod-created":
		return true
	default:
		return false
	}
}

func (r corootClickHouseCutoverRecord) creationAsset() (string, object, error) {
	if !r.validate() || r.Creating == "" {
		return "", nil, errCorootClickHouseCutover
	}
	switch r.Creating {
	case "copy-isolation-created", "copy-gate-created", "copy-pod-created":
		copyAssets, err := r.copyAssets()
		if err != nil {
			return "", nil, err
		}
		switch r.Creating {
		case "copy-isolation-created":
			return "ciliumnetworkpolicy.cilium.io", copyAssets.Isolation, nil
		case "copy-gate-created":
			return "configmap", copyAssets.Gate, nil
		default:
			return "pod", copyAssets.Pod, nil
		}
	}
	pod, claim, err := corootClickHouseFences(r.Rebind, r.FenceUser)
	if err != nil {
		return "", nil, err
	}
	switch r.Creating {
	case "pod-policy-created":
		return keeperPolicyKind, pod, nil
	case "claim-policy-created":
		return keeperPolicyKind, claim, nil
	}
	policy, uid := pod, r.PodFence.PolicyUID
	if r.Creating == "claim-binding-created" {
		policy, uid = claim, r.ClaimFence.PolicyUID
	}
	binding := benchmarkDenyBinding(text(policy, "metadata", "name"), uid)
	valueObject(binding, "metadata")["annotations"] = value(policy, "metadata", "annotations")
	return keeperBindingKind, binding, nil
}

func (j *corootClickHouseCutoverJournal) createAsset(ctx context.Context, phase string) (object, error) {
	next := j.record
	next.Creating = phase
	kind, desired, err := next.creationAsset()
	if err != nil {
		return nil, err
	}
	namespace, name := text(desired, "metadata", "namespace"), text(desired, "metadata", "name")
	var current object
	if j.record.Creating == phase {
		current, err = j.client.get(ctx, kind, namespace, name, true)
		if err != nil {
			return nil, err
		}
	} else if err := j.advance(ctx, next); err != nil {
		return nil, err
	}
	if current == nil {
		created, err := j.client.create(ctx, next.AttemptSource, desired)
		if err != nil {
			return nil, err
		}
		current, err = j.client.get(ctx, kind, namespace, name, false)
		if err != nil || benchmarkIdentity(current) != benchmarkIdentity(created) {
			return nil, errors.Join(err, errCorootClickHouseCutover)
		}
	}
	if err := j.recordCreatedAsset(ctx, kind, current, desired); err != nil {
		return nil, err
	}
	return current, nil
}

func (j *corootClickHouseCutoverJournal) recordCreatedAsset(ctx context.Context, kind string, current, desired object) error {
	if kind == "pod" {
		node := j.record.Stage.Before.Members[j.record.Stage.Ordinal].Node
		var err error
		desired, err = j.client.expectedCopyPodTopology(ctx, current, desired, node)
		if err != nil {
			return err
		}
	}
	observed, err := j.record.withCreatedAsset(desired, current)
	if err != nil {
		return err
	}
	return j.advance(ctx, observed)
}

func (r corootClickHouseCutoverRecord) withCreatedAsset(desired, current object) (corootClickHouseCutoverRecord, error) {
	id := benchmarkIdentity(current)
	namespace := text(desired, "metadata", "namespace")
	if !r.validate() || r.Creating == "" ||
		!recoveredNativeObject(current, text(desired, "apiVersion"), text(desired, "kind"), namespace) ||
		id.Name != text(desired, "metadata", "name") ||
		text(current, "metadata", "annotations", corootClickHouseCopyOwner) != text(desired, "metadata", "annotations", corootClickHouseCopyOwner) ||
		!reflect.DeepEqual(value(current, "metadata", "ownerReferences"), value(desired, "metadata", "ownerReferences")) {
		return r, errCorootClickHouseCutover
	}
	next := r
	switch r.Creating {
	case "copy-pod-created":
		if !matchStorageCopyVolumePod(current, current, desired, namespace, corootClickHouseCopyOwner) {
			return r, errCorootClickHouseCutover
		}
		next.CopyPod = id
	case "copy-gate-created":
		if !matchesCorootClickHouseCopyGate(current, desired, "hold") {
			return r, errCorootClickHouseCutover
		}
		next.CopyGate = id
	default:
		if !reflect.DeepEqual(value(current, "spec"), value(desired, "spec")) {
			return r, errCorootClickHouseCutover
		}
		switch r.Creating {
		case "pod-policy-created":
			next.PodFence.PolicyUID = id.UID
		case "pod-binding-created":
			next.PodFence.BindingUID = id.UID
		case "claim-policy-created":
			next.ClaimFence.PolicyUID = id.UID
		case "claim-binding-created":
			next.ClaimFence.BindingUID = id.UID
		case "copy-isolation-created":
			next.CopyIsolation = id
		}
	}
	next.Phase, next.Creating = r.Creating, ""
	if !validCorootClickHouseCutoverProgress(r, next) {
		return r, errCorootClickHouseCutover
	}
	return next, nil
}
