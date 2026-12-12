package main

import (
	"context"
	"errors"
	"reflect"
	"time"
)

func (c client) finishFleetDMCutover(ctx context.Context, cm object, applicationHealth func(context.Context) error) error {
	record, err := readFleetDMCutoverRecord(cm)
	if err != nil || c.context != "admin@prod" || applicationHealth == nil ||
		(record.Phase != "serving-v2" && record.Phase != "helm-resume-requested") {
		return errors.Join(err, errFleetDMCutoverJournal)
	}
	if err := c.verifyFleetDMRebindFence(ctx, record); err != nil {
		return err
	}
	activation := temporaryV2Activation{c: c, source: record.AttemptSource, owner: record.AttemptRun, pools: c.inventoryPools}
	storage, err := activation.observeRecoveryStorage(ctx, nil)
	if err != nil {
		return err
	}
	if err := proveFleetDMServingV2(ctx, c, record, record.Rebind.Claim, storage.Disks); err != nil {
		return err
	}
	if err := applicationHealth(ctx); err != nil {
		return err
	}
	if record.Phase == "serving-v2" {
		record.Phase = "helm-resume-requested"
		if err := c.advanceFleetDMCutover(ctx, cm, record); err != nil {
			return err
		}
	}
	if err := c.restoreFleetDMReconciliation(ctx, record); err != nil {
		return err
	}
	if err := c.removeFleetDMCopyWorkspace(ctx, record); err != nil {
		return err
	}
	if err := proveFleetDMServingV2(ctx, c, record, record.Rebind.Claim, storage.Disks); err != nil {
		return err
	}
	if err := applicationHealth(ctx); err != nil {
		return err
	}
	pending, err := c.get(ctx, "configmap", fleetDMCutoverJournalNamespace, fleetDMCutoverJournalName, false)
	actual, decodeErr := readFleetDMCutoverRecord(pending)
	if err != nil || decodeErr != nil || benchmarkIdentity(pending) != benchmarkIdentity(cm) || actual != record {
		return errors.Join(err, decodeErr, errFleetDMCutoverJournal)
	}
	record.Phase = "cutover-completed"
	return c.advanceFleetDMCutover(ctx, pending, record)
}

func (c client) restoreFleetDMReconciliation(ctx context.Context, record fleetDMCutoverRecord) error {
	original := record.Witness.Original
	helm, err := c.get(ctx, "helmrelease", fleetDMNamespace, fleetDMNamespace, false)
	if err != nil || !fleetDMExactHelmRelease(helm, original.HelmRelease) {
		return errors.Join(err, errFleetDMMySQLPause)
	}
	var writeErr error
	if fleetDMOwnedPause(helm, original.HelmRelease, record.Run, record.Source) {
		changes, err := fleetDMRestoreReleaseChanges(helm, original.HelmRelease, record.Run, record.Source, record.ExplicitHelmSuspend)
		if err != nil {
			return err
		}
		if err := sourceCurrent(ctx, c.run, record.AttemptSource); err != nil {
			return err
		}
		writeErr = c.patch(ctx, "helmrelease", fleetDMNamespace, helm, changes...)
	}
	if err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		observed, err := c.get(ctx, "helmrelease", fleetDMNamespace, fleetDMNamespace, false)
		if err != nil || !fleetDMReconciliationRestored(observed, original.HelmRelease, record.ExplicitHelmSuspend) {
			return errors.Join(err, errFleetDMMySQLPause)
		}
		return nil
	}); err != nil {
		return errors.Join(err, writeErr, errFleetDMMySQLPause)
	}
	return nil
}

func fleetDMReconciliationRestored(release object, expected benchmarkResource, explicitSuspend bool) bool {
	suspend := value(release, "spec", "suspend")
	generation, known := nativeObservationUint(value(release, "metadata", "generation"))
	observed, observedKnown := nativeObservationUint(value(release, "status", "observedGeneration"))
	status := valueObject(release, "status")
	return fleetDMExactHelmRelease(release, expected) && known && observedKnown && generation == observed &&
		conditionsTrue(status, "Ready") && !conditionsTrue(status, "Reconciling") &&
		value(release, "metadata", "annotations", fleetDMPauseOwner) == nil &&
		value(release, "metadata", "annotations", fleetDMFluxReconcile) == nil &&
		value(release, "metadata", "labels", fleetDMFluxReconcile) == nil &&
		(!explicitSuspend && suspend == nil || explicitSuspend && suspend == false)
}

func (c client) removeFleetDMCopyWorkspace(ctx context.Context, record fleetDMCutoverRecord) error {
	pod, err := c.get(ctx, "pod", fleetDMNamespace, fleetDMCopyPodStem+record.Run, true)
	if err != nil || pod != nil {
		return errors.Join(err, errFleetDMCopyQuiescence)
	}
	for _, asset := range []struct {
		key, collection string
		identity        benchmarkResource
	}{
		{"gate", "/api/v1/namespaces/" + fleetDMNamespace + "/configmaps/", record.Copy.Gate},
		{"isolation", "/apis/cilium.io/v2/namespaces/" + fleetDMNamespace + "/ciliumnetworkpolicies/", record.Copy.Isolation},
	} {
		kind, namespace, desired, err := fleetDMCopyAsset(record, asset.key)
		if err != nil {
			return err
		}
		name := text(desired, "metadata", "name")
		current, err := c.get(ctx, kind, namespace, name, true)
		if err != nil {
			return err
		}
		if current == nil {
			continue
		}
		if !recoveredNativeObject(current, text(desired, "apiVersion"), text(desired, "kind"), namespace) ||
			benchmarkIdentity(current) != asset.identity || text(current, "metadata", "annotations", fleetDMCopyOwner) != record.Run+":"+record.Source ||
			!reflect.DeepEqual(value(current, "spec"), value(desired, "spec")) {
			return errFleetDMCopyQuiescence
		}
		if err := removeScratch(ctx, c, record.AttemptSource, kind, namespace, asset.collection+asset.identity.Name, current); err != nil {
			return err
		}
	}
	return nil
}
