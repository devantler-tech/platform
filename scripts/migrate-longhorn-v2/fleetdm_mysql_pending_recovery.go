package main

import (
	"context"
	"errors"
	"reflect"
)

// The caller has verified the previous workflow's terminal state and current
// executor. This examines only the asset named by that workflow's persisted
// creation intent, before claiming the attempt or making any other change.
func (c client) reconcileFleetDMPendingAsset(ctx context.Context, r fleetDMCutoverRecord, restoreOriginal bool) (fleetDMCutoverRecord, error) {
	var kind, namespace string
	var desired object
	var err error
	switch {
	case r.Copy.Pending != "":
		kind, namespace, desired, err = fleetDMCopyAsset(r, r.Copy.Pending)
	case r.Rebind.Pending != "":
		var key string
		kind, key, desired, err = fleetDMRebindFenceAsset(r)
		if key != r.Rebind.Pending {
			return r, errFleetDMCutoverJournal
		}
	default:
		return r, nil
	}
	if err != nil {
		return r, err
	}
	actual, err := c.get(ctx, kind, namespace, text(desired, "metadata", "name"), true)
	if err != nil {
		return r, err
	}
	if actual == nil {
		if restoreOriginal {
			r.Copy.Pending, r.Rebind.Pending = "", ""
			r.Recovery = fleetDMOriginalRecoveryRequested
		}
		return r, nil
	}
	if err := c.proveFleetDMPendingAsset(ctx, r, namespace, actual, desired); err != nil {
		return r, err
	}
	if r.Copy.Pending != "" {
		r.Copy = r.Copy.withAsset(r.Copy.Pending, benchmarkIdentity(actual))
	} else {
		r.Rebind = r.Rebind.withFenceAsset(r.Rebind.Pending, benchmarkIdentity(actual))
	}
	return r, nil
}

func (c client) proveFleetDMPendingAsset(ctx context.Context, r fleetDMCutoverRecord, namespace string, actual, desired object) error {
	kind := text(desired, "kind")
	if !recoveredNativeObject(actual, text(desired, "apiVersion"), kind, namespace) ||
		text(actual, "metadata", "name") != text(desired, "metadata", "name") ||
		text(actual, "metadata", "annotations", fleetDMCopyOwner) != r.Run+":"+r.Source ||
		!reflect.DeepEqual(value(actual, "metadata", "ownerReferences"), value(desired, "metadata", "ownerReferences")) {
		return errFleetDMCutoverJournal
	}
	switch kind {
	case "ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding", "CiliumNetworkPolicy":
		if !reflect.DeepEqual(value(actual, "spec"), value(desired, "spec")) {
			return errFleetDMCutoverJournal
		}
	case "ConfigMap":
		if !reflect.DeepEqual(value(actual, "data"), value(desired, "data")) {
			return errFleetDMCutoverJournal
		}
	case "Pod":
		expected, err := c.expectedCopyPodTopology(ctx, actual, desired, r.Witness.Stage.Node)
		if err != nil || !matchStorageCopyVolumePodShape(actual, expected, namespace, fleetDMCopyOwner) ||
			!reflect.DeepEqual(value(actual, "spec", "nodeSelector"), value(desired, "spec", "nodeSelector")) {
			return errors.Join(err, errFleetDMCutoverJournal)
		}
	default:
		return errFleetDMCutoverJournal
	}
	return nil
}
