package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
)

func probeRustFSActivationAdmission(ctx context.Context, peer *http.Client, address *url.URL,
	r rustFSCopyRecord, policy object, allowWriter bool) error {
	path := "/api/v1/namespaces/" + rustFSNamespace + "/pods"
	name := text(policy, "metadata", "name")
	copyPod, err := rustFSCopyPod(r.Stage, r.Run, r.Source)
	if err != nil {
		return err
	}
	code, raw, err := benchmarkAdmissionRequest(ctx, peer, address, path, http.MethodPost, "application/json", copyPod)
	if err != nil || !benchmarkDenialMatches(code, raw, "", "pods", text(copyPod, "metadata", "name"), name, name, rustFSActivationFenceMessage) {
		return nativeReclaimProbeFailure("RustFS obsolete storage copier", code)
	}
	if !allowWriter {
		return nil
	}
	pod := rustFSActivationProbePod(r)
	code, raw, err = benchmarkAdmissionRequest(ctx, peer, address, path, http.MethodPost, "application/json", pod)
	var readback object
	if err != nil || code != http.StatusCreated || json.Unmarshal(raw, &readback) != nil ||
		text(readback, "metadata", "name") != text(pod, "metadata", "name") ||
		text(readback, "metadata", "namespace") != rustFSNamespace ||
		!rustFSDataMountFor(valueObject(readback, "spec"), r.Stage.Claim.Name) {
		return nativeReclaimProbeFailure("RustFS owned V2 writer", code)
	}
	pod = rustFSActivationProbePod(r)
	volume := value(pod, "spec", "volumes").([]any)[0].(object)
	valueObject(volume, "persistentVolumeClaim")["claimName"] = r.Original.Claim.Name
	code, raw, err = benchmarkAdmissionRequest(ctx, peer, address, path, http.MethodPost, "application/json", pod)
	if err != nil || !benchmarkDenialMatches(code, raw, "", "pods", text(pod, "metadata", "name"), name, name, rustFSActivationFenceMessage) {
		return nativeReclaimProbeFailure("RustFS retained claim writer", code)
	}
	return nil
}

func rustFSActivationProbePod(r rustFSCopyRecord) object {
	return rustFSWriterProbePod(r, r.ActivationReplicaSet, r.Stage.Claim.Name, rustFSCopyOwner)
}

func rustFSWriterProbePod(r rustFSCopyRecord, rs benchmarkResource, claim, ownerAnnotation string) object {
	pod := keeperPodProbe(claim)
	pod["metadata"] = object{
		"name": "lh-rustfs-writer-probe-" + r.Run, "namespace": rustFSNamespace,
		"annotations": object{ownerAnnotation: r.Run + ":" + r.Source},
		"ownerReferences": []any{object{
			"apiVersion": "apps/v1", "kind": "ReplicaSet", "name": rs.Name,
			"uid": rs.UID, "controller": true,
		}},
	}
	spec := valueObject(pod, "spec")
	sec := valueObject(spec, "securityContext")
	sec["runAsUser"], sec["runAsGroup"], sec["fsGroup"] = float64(10001), float64(10001), float64(10001)
	container := value(spec, "containers").([]any)[0].(object)
	container["name"], container["image"] = rustFSWorkload, rustFSImage
	container["volumeMounts"] = []any{object{"name": "data", "mountPath": "/data"}}
	volume := value(spec, "volumes").([]any)[0].(object)
	volume["name"] = "data"
	return pod
}
