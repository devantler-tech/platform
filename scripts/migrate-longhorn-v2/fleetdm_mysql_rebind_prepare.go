package main

import (
	"context"
	"errors"
	"time"
)

func (c client) requestFleetDMRebind(ctx context.Context, cm object) error {
	record, err := readFleetDMCutoverRecord(cm)
	if err != nil || record.Phase != "copy-detached" || c.context != "admin@prod" {
		return errors.Join(err, errFleetDMCutoverJournal)
	}
	if err := c.verifyFleetDMCopyQuiescence(ctx, record); err != nil {
		return err
	}
	record.Phase = "rebind-requested"
	return c.advanceFleetDMCutover(ctx, cm, record)
}

func (c client) createNextFleetDMRebindFenceAsset(ctx context.Context, cm object) error {
	record, err := readFleetDMCutoverRecord(cm)
	if err != nil || record.Phase != "rebind-requested" ||
		record.Rebind.Binding != (benchmarkResource{}) || c.context != "admin@prod" {
		return errors.Join(err, errFleetDMCutoverJournal)
	}
	kind, key, desired, err := fleetDMRebindFenceAsset(record)
	if err != nil {
		return err
	}
	owner, name := record.Run+":"+record.Source, text(desired, "metadata", "name")
	current, err := c.get(ctx, kind, "", name, true)
	if err != nil || current != nil {
		return errors.Join(err, errFleetDMCutoverJournal)
	}
	if record.Rebind.Pending == "" {
		record.Rebind.Pending = key
		if err := c.advanceFleetDMCutover(ctx, cm, record); err != nil {
			return err
		}
	} else if record.Rebind.Pending != key {
		return errFleetDMCutoverJournal
	}
	created, err := c.create(ctx, record.AttemptSource, desired)
	if err != nil || !recoveredNativeObject(created, benchmarkAdmissionAPI, text(desired, "kind"), "") ||
		text(created, "metadata", "name") != name || text(created, "metadata", "annotations", fleetDMCopyOwner) != owner {
		return errors.Join(err, errFleetDMCutoverJournal)
	}
	pending, err := c.get(ctx, "configmap", fleetDMCutoverJournalNamespace, fleetDMCutoverJournalName, false)
	if err != nil || benchmarkIdentity(pending) != benchmarkIdentity(cm) {
		return errors.Join(err, errFleetDMCutoverJournal)
	}
	decoded, err := readFleetDMCutoverRecord(pending)
	if err != nil || decoded != record {
		return errors.Join(err, errFleetDMCutoverJournal)
	}
	record.Rebind = record.Rebind.withFenceAsset(key, benchmarkIdentity(created))
	return c.advanceFleetDMCutover(ctx, pending, record)
}

func fleetDMRebindFenceAsset(record fleetDMCutoverRecord) (string, string, object, error) {
	desired, err := fleetDMMySQLClaimFence(record.Run, record.Source, record.Witness.Stage.PV.Name)
	if err != nil {
		return "", "", nil, err
	}
	if record.Rebind.Policy == (benchmarkResource{}) {
		return keeperPolicyKind, "policy", desired, nil
	}
	desired = benchmarkDenyBinding(text(desired, "metadata", "name"), record.Rebind.Policy.UID)
	valueObject(desired, "metadata")["annotations"] = object{fleetDMCopyOwner: record.Run + ":" + record.Source}
	return keeperBindingKind, "binding", desired, nil
}

func (r fleetDMRebindCheckpoint) withFenceAsset(key string, identity benchmarkResource) fleetDMRebindCheckpoint {
	r.Pending = ""
	if key == "policy" {
		r.Policy = identity
	} else {
		r.Binding = identity
	}
	return r
}

func (c client) verifyFleetDMRebindFence(ctx context.Context, record fleetDMCutoverRecord) error {
	desired, err := fleetDMMySQLClaimFence(record.Run, record.Source, record.Witness.Stage.PV.Name)
	if err != nil {
		return err
	}
	owner, name := record.Run+":"+record.Source, text(desired, "metadata", "name")
	policy, err := c.get(ctx, keeperPolicyKind, "", name, false)
	if err != nil {
		return err
	}
	binding, err := c.get(ctx, keeperBindingKind, "", name, false)
	receipt := benchmarkFenceReceipt{PolicyUID: record.Rebind.Policy.UID, BindingUID: record.Rebind.Binding.UID}
	if err != nil || !matchesOwnedBenchmarkFence(policy, binding, desired, receipt) ||
		text(policy, "metadata", "annotations", fleetDMCopyOwner) != owner ||
		text(binding, "metadata", "annotations", fleetDMCopyOwner) != owner {
		return errors.Join(err, errFleetDMClaimRebind)
	}
	return waitReadyWithin(ctx, 75*time.Second, func(ctx context.Context) error {
		return proveFleetDMMySQLClaimFence(ctx, c, record, desired, receipt)
	})
}

func (c client) requestFleetDMClaimRelease(ctx context.Context, cm object) error {
	record, err := readFleetDMCutoverRecord(cm)
	if err != nil || record.Phase != "rebind-requested" || record.Rebind.Pending != "" ||
		record.Rebind.Binding == (benchmarkResource{}) || c.context != "admin@prod" {
		return errors.Join(err, errFleetDMCutoverJournal)
	}
	if err := c.verifyFleetDMCopyQuiescence(ctx, record); err != nil {
		return err
	}
	if err := c.proveFleetDMRebindFences(ctx, record); err != nil {
		return err
	}
	if _, err := c.readFleetDMRebindStorage(ctx, record); err != nil {
		return err
	}
	record.Phase = "release-claims-requested"
	return c.advanceFleetDMCutover(ctx, cm, record)
}
