package main

import (
	"context"
	"errors"
	"maps"
	"reflect"
)

const (
	fleetDMFluxReconcile = "kustomize.toolkit.fluxcd.io/reconcile"
	fleetDMPauseOwner    = "storage.platform.devantler.tech/fleetdm-cutover-owner"
)

var errFleetDMMySQLPause = errors.New("the exact FleetDM Helm release reconciliation fence is unverified")

func (c client) pauseCurrentFleetDMRelease(ctx context.Context, record fleetDMCutoverRecord, preflight object) error {
	expected := record.Witness.Original.HelmRelease
	release, err := c.get(ctx, "helmrelease", fleetDMNamespace, fleetDMNamespace, false)
	if err != nil {
		return err
	}
	if !fleetDMPauseBasisUnchanged(preflight, release) {
		return errFleetDMMySQLPause
	}
	for range 3 {
		if fleetDMOwnedPause(release, expected, record.Run, record.Source) {
			return nil
		}
		if (value(release, "spec", "suspend") != nil) != record.ExplicitHelmSuspend {
			return errFleetDMMySQLPause
		}
		changes, err := fleetDMPauseReleaseChanges(release, expected, record.Run, record.Source)
		if err != nil {
			return err
		}
		if err := sourceCurrent(ctx, c.run, record.AttemptSource); err != nil {
			return err
		}
		err = c.patch(ctx, "helmrelease", fleetDMNamespace, release, changes...)
		if err == nil {
			return nil
		}
		current, readErr := c.get(ctx, "helmrelease", fleetDMNamespace, fleetDMNamespace, false)
		if readErr != nil {
			return errors.Join(err, readErr)
		}
		if fleetDMOwnedPause(current, expected, record.Run, record.Source) {
			return nil
		}
		if text(release, "metadata", "resourceVersion") == text(current, "metadata", "resourceVersion") ||
			!fleetDMPauseBasisUnchanged(release, current) {
			return err
		}
		release = current
	}
	return errFleetDMMySQLPause
}

// Helm can refresh status during source preflight or a pause retry. The
// declarative release and its custody must remain unchanged across either read.
func fleetDMPauseBasisUnchanged(previous, current object) bool {
	if benchmarkIdentity(previous) != benchmarkIdentity(current) ||
		!reflect.DeepEqual(value(previous, "spec"), value(current, "spec")) {
		return false
	}
	for _, field := range []string{"generation", "annotations", "labels", "ownerReferences", "finalizers", "deletionTimestamp"} {
		if !reflect.DeepEqual(value(previous, "metadata", field), value(current, "metadata", field)) {
			return false
		}
	}
	return true
}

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
