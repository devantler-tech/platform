package main

import (
	"context"
	"maps"
	"net/http"
	"net/url"
)

const openBaoStageRetirementFenceMessage = "This OpenBao staging storage is completing guarded retirement."

func probeOpenBaoRetirementFence(ctx context.Context, direct *http.Client, endpoint *url.URL,
	stage openBaoStageRetirementProgress, observed nativeRestoreDetachedObservation, policy object, index int) error {
	const root = "/api/v1/"
	const workspace = root + "namespaces/" + openBaoNamespace + "/"
	name := "lh-openbao-retire-probe-" + stage.ArchiveRun
	metadata := object{"name": name, "namespace": openBaoNamespace}
	path, resource := workspace+"pods", "pods"
	probe := keeperPodProbe(stage.Target.StagingClaim.Name)
	probe["metadata"] = metadata
	switch index {
	case 0:
		target := stage.Target.DestinationPV
		spec := maps.Clone(valueObject(observed.PV, "spec"))
		spec["persistentVolumeReclaimPolicy"] = "Delete"
		ops := append(identityTests(observed.PV), object{"op": "replace", "path": "/spec/persistentVolumeReclaimPolicy", "value": "Delete"})
		path, resource = root+"persistentvolumes", "persistentvolumes"
		status, raw, err := benchmarkAdmissionDryRun(ctx, direct, endpoint, path+"/"+target.Name, ops)
		if err != nil || !nativeReclaimAdmitted(status, raw, target, spec) {
			return nativeReclaimProbeFailure("openbao-stage-pv-policy", status)
		}
		probe = object{"apiVersion": "v1", "kind": "PersistentVolume", "metadata": object{"name": name}, "spec": spec}
	case 1:
		path, resource = workspace+"persistentvolumeclaims", "persistentvolumeclaims"
		probe = object{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": metadata, "spec": valueObject(observed.Claim, "spec")}
	case 2:
	default:
		return errOpenBaoProviderStorage
	}
	status, raw, err := benchmarkAdmissionRequest(ctx, direct, endpoint, path, http.MethodPost, "application/json", probe)
	policyName := text(policy, "metadata", "name")
	if err != nil || !benchmarkDenialMatches(status, raw, "", resource, name, policyName, policyName, openBaoStageRetirementFenceMessage) {
		return nativeReclaimProbeFailure("openbao-stage-alias", status)
	}
	return nil
}
