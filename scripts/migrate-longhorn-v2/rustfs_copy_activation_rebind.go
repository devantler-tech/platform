package main

import (
	"context"
	"errors"
	"maps"
	"reflect"
)

func (c client) rebindRustFSActivationReplicaSet(ctx context.Context, cm object, r rustFSCopyRecord, deployment, selected, policy object) error {
	if !rustFSActivationTemplate(deployment, r) || value(deployment, "spec", "replicas") != float64(0) ||
		r.ActivationFence.BindingUID == "" {
		return errRustFSCopy
	}
	if err := c.verifyRustFSCopyCustody(ctx, r); err != nil {
		return err
	}
	if err := c.verifyRustFSActivationStorageDetached(ctx, r); err != nil {
		return err
	}
	previous, err := c.get(ctx, "replicaset", rustFSNamespace, r.ActivationReplicaSet.Name, true)
	if err != nil || benchmarkIdentity(previous).UID == r.ActivationReplicaSet.UID {
		return errors.Join(err, errRustFSCopy)
	}
	next := r
	if r.ActivationReplacement == (benchmarkResource{}) {
		if !rustFSMatchesReplacementTemplate(deployment, selected, r) {
			return errRustFSCopy
		}
		next.ActivationReplacement = benchmarkIdentity(selected)
		return c.advanceRustFSCopy(ctx, cm, r, next)
	}
	next.ActivationReplicaSet, next.ActivationReplacement = r.ActivationReplacement, benchmarkResource{}
	desired, err := rustFSActivationFence(next)
	if err != nil {
		return err
	}
	current, binding, err := c.readRustFSFence(ctx, text(policy, "metadata", "name"))
	if err != nil || text(current, "metadata", "annotations", rustFSCopyOwner) != r.Run+":"+r.Source {
		return errors.Join(err, errRustFSCopy)
	}
	if matchesOwnedBenchmarkFence(current, binding, policy, r.ActivationFence) {
		// Keep the Deny binding installed. A serving API may briefly use
		// either specification, both of which reject the retained source.
		if err := c.verifyRustFSCopyCustody(ctx, r); err != nil {
			return err
		}
		return c.patch(ctx, reclaimPolicyKind, "", current,
			object{"op": "test", "path": "/spec", "value": valueObject(policy, "spec")},
			object{"op": "replace", "path": "/spec", "value": valueObject(desired, "spec")})
	}
	if !matchesOwnedBenchmarkFence(current, binding, desired, r.ActivationFence) {
		return errRustFSCopy
	}
	if err := c.proveRustFSActivationAdmission(ctx, next, desired, false); err != nil {
		return err
	}
	return c.advanceRustFSCopy(ctx, cm, r, next)
}

func rustFSMatchesReplacementTemplate(deployment, selected object, r rustFSCopyRecord) bool {
	if !rustFSActivationReplicaSet(selected, deployment, r) {
		return false
	}
	labels := maps.Clone(valueObject(selected, "spec", "template", "metadata", "labels"))
	delete(labels, "pod-template-hash")
	return reflect.DeepEqual(labels, valueObject(deployment, "spec", "template", "metadata", "labels")) &&
		reflect.DeepEqual(value(selected, "spec", "template", "metadata", "annotations"),
			value(deployment, "spec", "template", "metadata", "annotations")) &&
		reflect.DeepEqual(value(selected, "spec", "template", "spec"), value(deployment, "spec", "template", "spec"))
}
