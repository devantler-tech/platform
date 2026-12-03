package main

import (
	"errors"
	"maps"
)

const (
	fleetDMFluxReconcile = "kustomize.toolkit.fluxcd.io/reconcile"
	fleetDMPauseOwner    = "storage.platform.devantler.tech/fleetdm-cutover-owner"
)

var errFleetDMMySQLPause = errors.New("the exact FleetDM Helm release reconciliation fence is unverified")

func fleetDMPauseReleaseChanges(release object, expected benchmarkResource, run, source string) ([]object, error) {
	status := valueObject(release, "status")
	generation, known := nativeObservationUint(value(release, "metadata", "generation"))
	observed, observedKnown := nativeObservationUint(value(release, "status", "observedGeneration"))
	if !validBenchmarkOwner(run, source) || !fleetDMExactHelmRelease(release, expected) ||
		!known || !observedKnown || generation == 0 || generation != observed ||
		!conditionsTrue(status, "Ready") || conditionsTrue(status, "Reconciling") ||
		value(release, "metadata", "annotations", fleetDMPauseOwner) != nil ||
		value(release, "metadata", "annotations", fleetDMFluxReconcile) != nil ||
		value(release, "metadata", "labels", fleetDMFluxReconcile) != nil {
		return nil, errFleetDMMySQLPause
	}
	if suspend := value(release, "spec", "suspend"); suspend != nil && suspend != false {
		return nil, errFleetDMMySQLPause
	}
	annotations := maps.Clone(valueObject(release, "metadata", "annotations"))
	if annotations == nil {
		annotations = object{}
	}
	annotations[fleetDMFluxReconcile], annotations[fleetDMPauseOwner] = "disabled", run+":"+source
	return []object{
		{"op": "add", "path": "/metadata/annotations", "value": annotations},
		{"op": "add", "path": "/spec/suspend", "value": true},
	}, nil
}

func fleetDMRestoreReleaseChanges(release object, expected benchmarkResource, run, source string, originallyExplicit bool) ([]object, error) {
	if !fleetDMOwnedPause(release, expected, run, source) {
		return nil, errFleetDMMySQLPause
	}
	annotations := maps.Clone(valueObject(release, "metadata", "annotations"))
	delete(annotations, fleetDMFluxReconcile)
	delete(annotations, fleetDMPauseOwner)
	restore := object{"op": "remove", "path": "/spec/suspend"}
	if originallyExplicit {
		restore = object{"op": "replace", "path": "/spec/suspend", "value": false}
	}
	return []object{
		{"op": "test", "path": "/metadata/annotations/storage.platform.devantler.tech~1fleetdm-cutover-owner", "value": run + ":" + source},
		{"op": "test", "path": "/metadata/annotations/kustomize.toolkit.fluxcd.io~1reconcile", "value": "disabled"},
		{"op": "replace", "path": "/metadata/annotations", "value": annotations},
		restore,
	}, nil
}

func fleetDMExactHelmRelease(release object, expected benchmarkResource) bool {
	return recoveredNativeObject(release, "helm.toolkit.fluxcd.io/v2", "HelmRelease", fleetDMNamespace) &&
		benchmarkIdentity(release) == expected && expected.Name == fleetDMNamespace &&
		text(release, "spec", "chart", "spec", "version") == fleetDMMySQLChartVersion &&
		text(release, "status", "lastAttemptedRevision") == fleetDMMySQLChartVersion
}

func fleetDMOwnedPause(release object, expected benchmarkResource, run, source string) bool {
	return validBenchmarkOwner(run, source) && fleetDMExactHelmRelease(release, expected) &&
		value(release, "spec", "suspend") == true &&
		text(release, "metadata", "annotations", fleetDMFluxReconcile) == "disabled" &&
		text(release, "metadata", "annotations", fleetDMPauseOwner) == run+":"+source &&
		!conditionsTrue(valueObject(release, "status"), "Reconciling")
}
