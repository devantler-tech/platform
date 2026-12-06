package main

import (
	"context"
	"errors"
	"time"
)

func (c client) requestFleetDMWriterStart(ctx context.Context, cm object) error {
	record, err := readFleetDMCutoverRecord(cm)
	if err != nil || record.Phase != "replacement-bound" || c.context != "admin@prod" {
		return errors.Join(err, errFleetDMCutoverJournal)
	}
	if err := c.proveFleetDMRebindFences(ctx, record); err != nil {
		return err
	}
	if err := c.verifyFleetDMReplacementBound(ctx, record); err != nil {
		return err
	}
	record.Phase = "writer-start-requested"
	return c.advanceFleetDMCutover(ctx, cm, record)
}

func (c client) startFleetDMWriter(ctx context.Context, cm object) error {
	record, err := readFleetDMCutoverRecord(cm)
	if err != nil || record.Phase != "writer-start-requested" || c.context != "admin@prod" {
		return errors.Join(err, errFleetDMCutoverJournal)
	}
	original := record.Witness.Original
	helm, err := c.get(ctx, "helmrelease", fleetDMNamespace, fleetDMNamespace, false)
	if err != nil || !fleetDMOwnedPause(helm, original.HelmRelease, record.Run, record.Source) {
		return errors.Join(err, errFleetDMMySQLPause)
	}
	controller, err := c.get(ctx, "statefulset", fleetDMNamespace, fleetDMMySQLController, false)
	if err != nil {
		return err
	}
	if !fleetDMWriterStartObserved(controller, original) {
		if err := c.startFleetDMStoppedWriter(ctx, record, helm, controller); err != nil {
			return err
		}
	}
	record.Phase = "writer-started"
	return c.advanceFleetDMCutover(ctx, cm, record)
}

func (c client) startFleetDMStoppedWriter(ctx context.Context, record fleetDMCutoverRecord, helm, controller object) error {
	original := record.Witness.Original
	plan := fleetDMClaimRebind{Source: original, Stage: record.Witness.Stage}
	if !plan.controllerStopped(helm, controller) {
		return errFleetDMServingV2
	}
	if err := c.verifyFleetDMRebindFence(ctx, record); err != nil {
		return err
	}
	if err := c.verifyFleetDMReplacementBound(ctx, record); err != nil {
		return err
	}
	policy, err := fleetDMMySQLCopyFence(record, record.Copy.Executor)
	if err != nil {
		return err
	}
	receipt := benchmarkFenceReceipt{PolicyUID: record.Copy.Policy.UID, BindingUID: record.Copy.Binding.UID}
	if err := removeOwnedStorageFence(ctx, c, record.AttemptSource, policy, receipt, fleetDMCopyOwner); err != nil {
		return err
	}
	if err := c.verifyFleetDMReplacementBound(ctx, record); err != nil {
		return err
	}
	if err := sourceCurrent(ctx, c.run, record.AttemptSource); err != nil {
		return err
	}
	writeErr := c.patch(ctx, "statefulset", fleetDMNamespace, controller,
		object{"op": "test", "path": "/spec/replicas", "value": 0},
		object{"op": "replace", "path": "/spec/replicas", "value": 1})
	current, err := c.get(ctx, "statefulset", fleetDMNamespace, fleetDMMySQLController, false)
	if err != nil || !fleetDMWriterStartObserved(current, original) {
		return errors.Join(err, writeErr, errFleetDMServingV2)
	}
	return nil
}

func fleetDMWriterStartObserved(controller object, original fleetDMMySQLSource) bool {
	return recoveredNativeObject(controller, "apps/v1", "StatefulSet", fleetDMNamespace) &&
		benchmarkIdentity(controller) == original.Controller &&
		value(controller, "metadata", "generation") == original.Generation+2 &&
		value(controller, "spec", "replicas") == float64(1) &&
		text(controller, "status", "currentRevision") == original.Revision &&
		text(controller, "status", "updateRevision") == original.Revision
}

func (c client) acceptFleetDMServingV2(ctx context.Context, cm object, applicationHealth func(context.Context) error) error {
	record, err := readFleetDMCutoverRecord(cm)
	if err != nil || record.Phase != "writer-started" || c.context != "admin@prod" || applicationHealth == nil {
		return errors.Join(err, errFleetDMCutoverJournal)
	}
	activation := temporaryV2Activation{c: c, source: record.AttemptSource, owner: record.AttemptRun, pools: c.inventoryPools}
	storage, err := activation.observeRecoveryStorage(ctx, nil)
	if err != nil {
		return err
	}
	if err := waitReadyWithin(ctx, 6*time.Minute, func(ctx context.Context) error {
		if err := proveFleetDMServingV2(ctx, c, record, record.Rebind.Claim, storage.Disks); err != nil {
			return err
		}
		if err := applicationHealth(ctx); err != nil {
			return err
		}
		return proveFleetDMServingV2(ctx, c, record, record.Rebind.Claim, storage.Disks)
	}); err != nil {
		return err
	}
	record.Phase = "serving-v2"
	return c.advanceFleetDMCutover(ctx, cm, record)
}
