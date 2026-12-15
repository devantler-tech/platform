package main

import (
	"errors"
	"maps"
	"reflect"
)

const fleetDMTemplateAdoptionOwner = "storage.platform.devantler.tech/fleetdm-template-adoption"

var errFleetDMTemplateAdoption = errors.New("the exact FleetDM V2 controller adoption is unverified")

func fleetDMV2ControllerReplacement(sts object, original benchmarkResource, run, source string) (object, error) {
	if !validBenchmarkOwner(run, source) || !recoveredNativeObject(sts, "apps/v1", "StatefulSet", fleetDMNamespace) ||
		!stageResourceMatches(original, fleetDMMySQLController, fleetDMNamespace) || benchmarkIdentity(sts) != original ||
		!fleetDMMySQLStatefulSource(sts) || !absentOrEmptyArray(value(sts, "metadata", "ownerReferences")) ||
		!absentOrEmptyArray(value(sts, "metadata", "finalizers")) ||
		text(sts, "metadata", "labels", "app.kubernetes.io/managed-by") != "Helm" ||
		text(sts, "metadata", "annotations", "meta.helm.sh/release-name") != fleetDMNamespace ||
		text(sts, "metadata", "annotations", "meta.helm.sh/release-namespace") != fleetDMNamespace ||
		value(sts, "metadata", "annotations", fleetDMTemplateAdoptionOwner) != nil ||
		text(sts, "spec", "updateStrategy", "type") != "RollingUpdate" {
		return nil, errFleetDMTemplateAdoption
	}
	spec := maps.Clone(valueObject(sts, "spec"))
	templates := spec["volumeClaimTemplates"].([]any)
	claimTemplate := maps.Clone(templates[0].(object))
	claimSpec := maps.Clone(valueObject(claimTemplate, "spec"))
	claimSpec["storageClassName"] = "longhorn-v2"
	claimTemplate["spec"] = claimSpec
	spec["volumeClaimTemplates"] = []any{claimTemplate}
	spec["updateStrategy"] = object{"type": "OnDelete"}
	annotations := maps.Clone(valueObject(sts, "metadata", "annotations"))
	annotations[fleetDMTemplateAdoptionOwner] = run + ":" + source
	return object{"apiVersion": "apps/v1", "kind": "StatefulSet",
		"metadata": object{"name": original.Name, "namespace": original.Namespace,
			"labels": maps.Clone(valueObject(sts, "metadata", "labels")), "annotations": annotations},
		"spec": spec,
	}, nil
}

func fleetDMAdoptedControllerMatches(current, desired object, original benchmarkResource) bool {
	replacement := benchmarkIdentity(current)
	return recoveredNativeObject(current, "apps/v1", "StatefulSet", fleetDMNamespace) &&
		stageResourceMatches(replacement, original.Name, original.Namespace) && replacement.UID != original.UID &&
		fleetDMControllerHasShape(current, desired)
}

func fleetDMControllerHasShape(current, desired object) bool {
	return text(current, "apiVersion") == "apps/v1" && text(current, "kind") == "StatefulSet" &&
		text(current, "metadata", "name") == fleetDMMySQLController &&
		text(current, "metadata", "namespace") == fleetDMNamespace &&
		value(current, "metadata", "deletionTimestamp") == nil &&
		absentOrEmptyArray(value(current, "metadata", "ownerReferences")) && absentOrEmptyArray(value(current, "metadata", "finalizers")) &&
		reflect.DeepEqual(value(current, "metadata", "labels"), value(desired, "metadata", "labels")) &&
		reflect.DeepEqual(value(current, "metadata", "annotations"), value(desired, "metadata", "annotations")) &&
		reflect.DeepEqual(value(current, "spec"), value(desired, "spec"))
}

func qualifyFleetDMTemplateOrphan(sts, pod, claim object, serving fleetDMServingV2,
	expectedClaim benchmarkResource, expectedPV, run, source string,
) error {
	if _, err := fleetDMV2ControllerReplacement(sts, serving.Controller, run, source); err != nil {
		return err
	}
	if text(sts, "status", "currentRevision") != serving.Revision ||
		!fleetDMAdoptedPodUnchanged(pod, serving.Controller, serving) ||
		!fleetDMTemplateClaimMatches(claim, expectedClaim, expectedPV) {
		return errFleetDMTemplateAdoption
	}
	return nil
}

// A timed-out orphan request may have removed the controller. Recreate it only
// after the same serving Pod and its revision have lost their old owner.
func fleetDMOrphanedTemplateMatches(controller, pod, claim, revision object, serving fleetDMServingV2,
	expectedClaim, expectedRevision benchmarkResource, expectedPV string,
) bool {
	return controller == nil && fleetDMTemplatePodUnchanged(pod, serving) &&
		absentOrEmptyArray(value(pod, "metadata", "ownerReferences")) &&
		stageResourceMatches(expectedRevision, serving.Revision, fleetDMNamespace) &&
		recoveredNativeObject(revision, "apps/v1", "ControllerRevision", fleetDMNamespace) &&
		benchmarkIdentity(revision) == expectedRevision &&
		absentOrEmptyArray(value(revision, "metadata", "ownerReferences")) &&
		fleetDMTemplateClaimMatches(claim, expectedClaim, expectedPV)
}

func fleetDMTemplateClaimMatches(claim object, expected benchmarkResource, pv string) bool {
	return stageResourceMatches(expected, fleetDMMySQLClaim, fleetDMNamespace) && kubeName.MatchString(pv) &&
		recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", fleetDMNamespace) &&
		benchmarkIdentity(claim) == expected && absentOrEmptyArray(value(claim, "metadata", "ownerReferences")) &&
		text(claim, "status", "phase") == "Bound" && text(claim, "spec", "storageClassName") == "longhorn-v2" &&
		text(claim, "spec", "volumeName") == pv
}

func fleetDMAdoptedPodUnchanged(pod object, controller benchmarkResource, original fleetDMServingV2) bool {
	return fleetDMMySQLPodOwnedBy(pod, controller) && fleetDMTemplatePodUnchanged(pod, original)
}

func (s fleetDMServingV2) matchesReleaseImage(release object) bool {
	tag, digest, _ := s.mysqlArtifact()
	image := valueObject(release, "spec", "values", "mysql", "image")
	return digest != "" && (tag == "" || text(image, "repository")+":"+text(image, "tag") == tag)
}

func fleetDMTemplatePodUnchanged(pod object, original fleetDMServingV2) bool {
	tag, digest, _ := original.mysqlArtifact()
	containers, _ := value(pod, "status", "containerStatuses").([]any)
	if digest == "" || !recoveredNativeObject(pod, "v1", "Pod", fleetDMNamespace) || benchmarkIdentity(pod) != original.Pod ||
		text(pod, "spec", "nodeName") != original.Node ||
		text(pod, "metadata", "labels", "controller-revision-hash") != original.Revision ||
		(tag != "" && !fleetDMMySQLDeclarationMatches(pod, tag)) ||
		text(pod, "status", "phase") != "Running" || !ready(valueObject(pod, "status")) ||
		!fleetDMMySQLMountsSource(pod) || len(containers) != 1 {
		return false
	}
	mysql, _ := containers[0].(object)
	return text(mysql, "name") == "mysql" && text(mysql, "imageID") == digest &&
		value(mysql, "ready") == true && text(mysql, "containerID") == original.Process &&
		text(mysql, "state", "running", "startedAt") == original.StartedAt
}

func fleetDMRestoreTemplateRollingUpdate(current, desired, pod object, original fleetDMServingV2, strategy object) ([]object, error) {
	generation, ok := nativeObservationUint(value(current, "metadata", "generation"))
	observed, observedOK := nativeObservationUint(value(current, "status", "observedGeneration"))
	if !fleetDMAdoptedControllerMatches(current, desired, original.Controller) ||
		!fleetDMAdoptedPodUnchanged(pod, benchmarkIdentity(current), original) ||
		!ok || !observedOK || generation == 0 || generation != observed ||
		value(current, "status", "readyReplicas") != float64(1) ||
		text(current, "status", "currentRevision") != original.Revision ||
		text(current, "status", "updateRevision") != original.Revision ||
		text(strategy, "type") != "RollingUpdate" {
		return nil, errFleetDMTemplateAdoption
	}
	return []object{
		{"op": "test", "path": "/spec/updateStrategy", "value": object{"type": "OnDelete"}},
		{"op": "replace", "path": "/spec/updateStrategy", "value": strategy},
	}, nil
}

func fleetDMTemplateHelmActivationChanges(release object, expected benchmarkResource, run, source string, explicitSuspend bool) ([]object, error) {
	if !fleetDMOwnedPause(release, expected, run, source) ||
		text(release, "spec", "values", "mysql", "primary", "persistence", "storageClass") != "hcloud" {
		return nil, errFleetDMTemplateAdoption
	}
	suspend := object{"op": "remove", "path": "/spec/suspend"}
	if explicitSuspend {
		suspend = object{"op": "replace", "path": "/spec/suspend", "value": false}
	}
	const storagePath = "/spec/values/mysql/primary/persistence/storageClass"
	return []object{
		{"op": "test", "path": "/metadata/annotations/storage.platform.devantler.tech~1fleetdm-cutover-owner", "value": run + ":" + source},
		{"op": "test", "path": "/metadata/annotations/kustomize.toolkit.fluxcd.io~1reconcile", "value": "disabled"},
		{"op": "test", "path": "/spec/suspend", "value": true},
		{"op": "test", "path": storagePath, "value": "hcloud"},
		{"op": "replace", "path": storagePath, "value": "longhorn-v2"},
		suspend,
	}, nil
}
