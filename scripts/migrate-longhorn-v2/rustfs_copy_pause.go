package main

import "maps"

const fluxReconcileAnnotation = "kustomize.toolkit.fluxcd.io/reconcile"

func rustFSReleaseSpecDigest(release object) (string, error) {
	spec := maps.Clone(valueObject(release, "spec"))
	delete(spec, "suspend")
	return seedSpecDigest(object{"spec": spec})
}

func rustFSRecordedRelease(release object, r rustFSCopyRecord) bool {
	digest, err := rustFSReleaseSpecDigest(release)
	return err == nil && digest == r.ReleaseSpec && benchmarkIdentity(release) == r.Original.Release
}

func rustFSOwnsRecordedPause(release object, r rustFSCopyRecord) bool {
	return rustFSRecordedRelease(release, r) && rustFSOwnsPausedRelease(release, r.Original.Release, r.Run, r.Source)
}

func rustFSReleasePauseChanges(release object, expected benchmarkResource, run, source string) ([]object, error) {
	if !validBenchmarkOwner(run, source) || benchmarkIdentity(release) != expected || !rustFSReleaseReady(release) ||
		conditionsTrue(valueObject(release, "status"), "Reconciling") ||
		value(release, "metadata", "annotations", rustFSCopyOwner) != nil ||
		value(release, "metadata", "annotations", fluxReconcileAnnotation) != nil ||
		value(release, "metadata", "labels", fluxReconcileAnnotation) != nil {
		return nil, errRustFSCopy
	}
	if suspend := value(release, "spec", "suspend"); suspend != nil && suspend != false {
		return nil, errRustFSCopy
	}
	annotations := rustFSCopyAnnotations(release, run, source)
	annotations[fluxReconcileAnnotation] = "disabled"
	return []object{
		{"op": "add", "path": "/metadata/annotations", "value": annotations},
		{"op": "add", "path": "/spec/suspend", "value": true},
	}, nil
}

func rustFSCopyAnnotations(o object, run, source string) object {
	annotations := maps.Clone(valueObject(o, "metadata", "annotations"))
	if annotations == nil {
		annotations = object{}
	}
	annotations[rustFSCopyOwner] = run + ":" + source
	return annotations
}

func rustFSOwnsPausedRelease(release object, expected benchmarkResource, run, source string) bool {
	return validBenchmarkOwner(run, source) && benchmarkIdentity(release) == expected &&
		recoveredNativeObject(release, "helm.toolkit.fluxcd.io/v2", "HelmRelease", rustFSNamespace) &&
		expected.Name == rustFSRelease && text(release, "spec", "chartRef", "kind") == "OCIRepository" &&
		text(release, "spec", "chartRef", "name") == rustFSRelease && value(release, "spec", "suspend") == true &&
		text(release, "metadata", "annotations", rustFSCopyOwner) == run+":"+source &&
		text(release, "metadata", "annotations", fluxReconcileAnnotation) == "disabled" &&
		!conditionsTrue(valueObject(release, "status"), "Reconciling")
}

func rustFSReleaseResumeChanges(release object, expected benchmarkResource, run, source string, explicit bool) ([]object, error) {
	if !rustFSOwnsPausedRelease(release, expected, run, source) {
		return nil, errRustFSCopy
	}
	annotations := maps.Clone(valueObject(release, "metadata", "annotations"))
	delete(annotations, fluxReconcileAnnotation)
	delete(annotations, rustFSCopyOwner)
	restore := object{"op": "remove", "path": "/spec/suspend"}
	if explicit {
		restore = object{"op": "replace", "path": "/spec/suspend", "value": false}
	}
	return []object{
		{"op": "test", "path": "/metadata/annotations/storage.platform.devantler.tech~1rustfs-copy-owner", "value": run + ":" + source},
		{"op": "test", "path": "/metadata/annotations/kustomize.toolkit.fluxcd.io~1reconcile", "value": "disabled"},
		{"op": "replace", "path": "/metadata/annotations", "value": annotations},
		restore,
	}, nil
}

func rustFSStopDeploymentChanges(deployment object, original rustFSSource, run, source string) ([]object, error) {
	generation, known := nativeObservationUint(value(deployment, "metadata", "generation"))
	if !validBenchmarkOwner(run, source) || benchmarkIdentity(deployment) != original.Deployment || !rustFSDeploymentReady(deployment) ||
		!known || generation != original.Generation || value(deployment, "metadata", "annotations", rustFSCopyOwner) != nil {
		return nil, errRustFSCopy
	}
	return []object{
		{"op": "test", "path": "/spec/replicas", "value": 1},
		{"op": "add", "path": "/metadata/annotations", "value": rustFSCopyAnnotations(deployment, run, source)},
		{"op": "replace", "path": "/spec/replicas", "value": 0},
	}, nil
}

func rustFSQuietDeployment(deployment object, original rustFSSource, run, source string) bool {
	generation, known := nativeObservationUint(value(deployment, "metadata", "generation"))
	if !validBenchmarkOwner(run, source) || !recoveredNativeObject(deployment, "apps/v1", "Deployment", rustFSNamespace) ||
		benchmarkIdentity(deployment) != original.Deployment || original.Deployment.Name != rustFSWorkload ||
		!known || generation <= original.Generation || value(deployment, "metadata", "generation") != value(deployment, "status", "observedGeneration") ||
		value(deployment, "spec", "replicas") != float64(0) ||
		text(deployment, "metadata", "annotations", rustFSCopyOwner) != run+":"+source ||
		!rustFSDataMount(valueObject(deployment, "spec", "template", "spec")) {
		return false
	}
	for _, field := range []string{"replicas", "readyReplicas", "updatedReplicas", "availableReplicas", "terminatingReplicas"} {
		if count := value(deployment, "status", field); count != nil && count != float64(0) {
			return false
		}
	}
	return true
}
