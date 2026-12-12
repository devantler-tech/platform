package main

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
)

const rustFSVolumeFenceMessage = "The RustFS storage volume handle belongs to its existing retained persistent volume."

func rustFSVolumeAliasFence(r rustFSCopyRecord) object {
	quote := strconv.Quote
	references := func(root string) string {
		return "has(" + root + ".spec.csi) && " + root + ".spec.csi.driver == 'driver.longhorn.io' && (" +
			root + ".spec.csi.volumeHandle == " + quote(r.Original.Volume.Name) + " || " +
			root + ".spec.csi.volumeHandle == " + quote(r.Stage.Volume.Name) + ")"
	}
	match := "(" + references("object") + ") || (oldObject != null && (" + references("oldObject") + "))"
	owned := func(id benchmarkResource, handle string) string {
		return "(object.metadata.name == " + quote(id.Name) + " && dyn(object.metadata).uid == " + quote(id.UID) +
			" && object.spec.csi.volumeHandle == " + quote(handle) + ")"
	}
	safeUpdate := "request.operation == 'UPDATE' && has(object.spec.csi) && has(oldObject.spec.csi) && " +
		"object.spec.csi.driver == 'driver.longhorn.io' && oldObject.spec.csi.volumeHandle == object.spec.csi.volumeHandle && " +
		"has(object.spec.claimRef) && has(oldObject.spec.claimRef) && object.spec.claimRef == oldObject.spec.claimRef && " +
		"object.spec.persistentVolumeReclaimPolicy == 'Retain' && (" +
		owned(r.Original.PV, r.Original.Volume.Name) + " || " + owned(r.Stage.PV, r.Stage.Volume.Name) + ")"
	policy := benchmarkReferencePolicy("lh-rustfs-volume-handles-"+r.Run, "", "v1", "Cluster",
		[]any{"persistentvolumes"}, match, safeUpdate)
	value(policy, "spec", "validations").([]any)[0].(object)["message"] = rustFSVolumeFenceMessage
	return policy
}

func probeRustFSVolumeFence(ctx context.Context, peer *http.Client, address *url.URL, r rustFSCopyRecord, policy object) error {
	policyName := text(policy, "metadata", "name")
	for _, handle := range []string{r.Original.Volume.Name, r.Stage.Volume.Name} {
		probe := "lh-rustfs-pv-probe-" + r.Run
		pv := object{"apiVersion": "v1", "kind": "PersistentVolume", "metadata": object{"name": probe},
			"spec": object{
				"capacity": object{"storage": rustFSSize}, "accessModes": []any{"ReadWriteOnce"},
				"volumeMode": "Filesystem", "persistentVolumeReclaimPolicy": "Retain",
				"csi": object{"driver": "driver.longhorn.io", "volumeHandle": handle, "fsType": "ext4"},
			}}
		code, raw, err := benchmarkAdmissionRequest(ctx, peer, address, "/api/v1/persistentvolumes", http.MethodPost, "application/json", pv)
		if err != nil || !benchmarkDenialMatches(code, raw, "", "persistentvolumes", probe, policyName, policyName, rustFSVolumeFenceMessage) {
			return nativeReclaimProbeFailure("RustFS duplicate Longhorn volume handle", code)
		}
	}
	return nil
}
