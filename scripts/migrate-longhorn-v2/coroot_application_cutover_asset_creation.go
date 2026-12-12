package main

import (
	"context"
	"errors"
	"reflect"
)

func isCorootApplicationCopyAsset(phase string) bool {
	switch phase {
	case "copy-policy-created", "copy-gate-created", "copy-pod-created":
		return true
	default:
		return false
	}
}

func (r corootApplicationCutoverRecord) copyAsset() (string, object, error) {
	if !r.valid() {
		return "", nil, errCorootApplicationCopy
	}
	switch r.Creating {
	case "copy-policy-created":
		return "ciliumnetworkpolicy.cilium.io", corootApplicationCopyIsolation.denyPolicy(r.Run, r.Source, corootApplicationCopyOwner), nil
	case "copy-gate-created":
		return "configmap", corootApplicationCopyGate(r.Run, r.Source), nil
	case "copy-pod-created":
		pod, err := corootApplicationCopyPod(r.Stage, r.Run, r.Source)
		return "pod", pod, err
	default:
		return "", nil, errCorootApplicationCopy
	}
}

func (r corootApplicationCutoverRecord) withCopyAsset(desired, observed object) (corootApplicationCutoverRecord, error) {
	next, id := r, benchmarkIdentity(observed)
	if !recoveredNativeObject(observed, text(desired, "apiVersion"), text(desired, "kind"), corootApplicationNamespace) ||
		id.Name != text(desired, "metadata", "name") || value(observed, "metadata", "ownerReferences") != nil ||
		!reflect.DeepEqual(value(observed, "metadata", "annotations"), value(desired, "metadata", "annotations")) {
		return r, errCorootApplicationCopy
	}
	switch r.Creating {
	case "copy-policy-created":
		if !reflect.DeepEqual(value(observed, "spec"), value(desired, "spec")) {
			return r, errCorootApplicationCopy
		}
		next.CopyPolicy = id
	case "copy-gate-created":
		next.CopyGate = id
		if !corootApplicationCopyGateMatches(observed, next, "hold") {
			return r, errCorootApplicationCopy
		}
	case "copy-pod-created":
		if !matchStorageCopyVolumePod(observed, observed, desired, corootApplicationNamespace, corootApplicationCopyOwner) {
			return r, errCorootApplicationCopy
		}
		next.CopyPod = id
	default:
		return r, errCorootApplicationCopy
	}
	next.Phase, next.Creating = r.Creating, ""
	if !r.canAdvance(next) {
		return r, errCorootApplicationCopy
	}
	return next, nil
}

func (j *corootApplicationCutoverJournal) createCopyAsset(ctx context.Context, phase string, disks []cnpgRecoveryDiskBinding) error {
	r, intent := j.record, j.record
	intent.Creating = phase
	if j.client.context != "admin@prod" || r != intent && !r.canAdvance(intent) {
		return errCorootApplicationCopy
	}
	kind, desired, err := intent.copyAsset()
	if err != nil {
		return err
	}
	if err := j.verifyServingPeer(ctx, disks); err != nil {
		return err
	}
	if _, err := j.read(ctx, r); err != nil {
		return err
	}
	name := text(desired, "metadata", "name")
	observed, err := j.client.get(ctx, kind, corootApplicationNamespace, name, true)
	if err != nil {
		return err
	}
	if r.Creating == "" {
		if observed != nil {
			return errCorootApplicationCopy
		}
		if err := j.advance(ctx, intent); err != nil {
			return err
		}
	}
	if observed == nil {
		created, err := j.client.create(ctx, intent.AttemptSource, desired)
		if err != nil {
			return err
		}
		observed, err = j.client.get(ctx, kind, corootApplicationNamespace, name, false)
		if err != nil || benchmarkIdentity(observed) != benchmarkIdentity(created) {
			return errors.Join(err, errCorootApplicationCopy)
		}
	}
	if kind == "pod" {
		node := intent.Stage.Before.Members[intent.Stage.Ordinal].Node.Name
		desired, err = j.client.expectedCopyPodTopology(ctx, observed, desired, node)
		if err != nil {
			return err
		}
	}
	next, err := intent.withCopyAsset(desired, observed)
	if err != nil {
		return err
	}
	return j.advance(ctx, next)
}
