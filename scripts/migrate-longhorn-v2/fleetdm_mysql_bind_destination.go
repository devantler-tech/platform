package main

import (
	"context"
	"errors"
	"time"
)

func (c client) bindFleetDMReplacementClaim(ctx context.Context, cm object) error {
	record, err := readFleetDMCutoverRecord(cm)
	if err != nil || c.context != "admin@prod" || (record.Phase != "replacement-created" && record.Phase != "replacement-bind-requested") {
		return errors.Join(err, errFleetDMCutoverJournal)
	}
	if err := c.proveFleetDMRebindFences(ctx, record); err != nil {
		return err
	}
	if record.Phase == "replacement-created" {
		record.Phase = "replacement-bind-requested"
		if err := c.advanceFleetDMCutover(ctx, cm, record); err != nil {
			return err
		}
	}
	storage, replacement, err := c.readFleetDMReplacement(ctx, record)
	if err != nil {
		return err
	}
	var writeErr error
	if text(storage.staged, "spec", "claimRef", "uid") != record.Rebind.Claim.UID {
		plan := fleetDMClaimRebind{Source: record.Witness.Original, Stage: record.Witness.Stage}
		changes, err := plan.rebindChanges(storage.helm, storage.controller, storage.original, storage.staged, storage.backend, replacement)
		if err != nil {
			return err
		}
		if err := sourceCurrent(ctx, c.run, record.AttemptSource); err != nil {
			return err
		}
		writeErr = c.patch(ctx, "persistentvolume", "", storage.staged, changes...)
	}
	if err := waitReadyWithin(ctx, 90*time.Second, func(ctx context.Context) error {
		return c.verifyFleetDMReplacementBound(ctx, record)
	}); err != nil {
		return errors.Join(err, writeErr, errFleetDMClaimRebind)
	}
	pending, err := c.get(ctx, "configmap", fleetDMCutoverJournalNamespace, fleetDMCutoverJournalName, false)
	actual, decodeErr := readFleetDMCutoverRecord(pending)
	if err != nil || decodeErr != nil || benchmarkIdentity(pending) != benchmarkIdentity(cm) || actual != record {
		return errors.Join(err, decodeErr, errFleetDMCutoverJournal)
	}
	record.Phase = "replacement-bound"
	return c.advanceFleetDMCutover(ctx, pending, record)
}

func (c client) readFleetDMReplacement(ctx context.Context, record fleetDMCutoverRecord) (fleetDMRebindStorage, object, error) {
	storage, err := c.readFleetDMRebindStorage(ctx, record)
	if err != nil || text(storage.original, "status", "phase") != "Released" {
		return storage, nil, errors.Join(err, errFleetDMClaimRebind)
	}
	removed, err := c.get(ctx, "persistentvolumeclaim", fleetDMNamespace, record.Witness.Stage.Claim.Name, true)
	if err != nil || removed != nil {
		return storage, nil, errors.Join(err, errFleetDMClaimRebind)
	}
	replacement, err := c.get(ctx, "persistentvolumeclaim", fleetDMNamespace, fleetDMMySQLClaim, false)
	desired := fleetDMReplacementClaimAsset(record.Witness.Stage.PV.Name)
	if err != nil || benchmarkIdentity(replacement) != record.Rebind.Claim || !fleetDMReplacementMatches(record, replacement, desired) {
		return storage, nil, errors.Join(err, errFleetDMClaimRebind)
	}
	return storage, replacement, nil
}

func (c client) verifyFleetDMReplacementBound(ctx context.Context, record fleetDMCutoverRecord) error {
	storage, replacement, err := c.readFleetDMReplacement(ctx, record)
	_, target := fleetDMRetainedClaims(record)
	target.identity = record.Rebind.Claim
	if err != nil || !target.matchesBoundClaim(replacement, storage.staged) {
		return errors.Join(err, errFleetDMClaimRebind)
	}
	return nil
}
