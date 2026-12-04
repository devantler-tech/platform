package main

import (
	"context"
	"errors"
	"reflect"
	"time"
)

func (c client) releaseFleetDMRetainedClaims(ctx context.Context, cm object) error {
	record, err := readFleetDMCutoverRecord(cm)
	if err != nil || record.Phase != "release-claims-requested" || c.context != "admin@prod" {
		return errors.Join(err, errFleetDMCutoverJournal)
	}
	original, stage := fleetDMRetainedClaims(record)
	// Release the staging claim first. The original remains bound during the
	// staging-release checkpoint and each PV keeps its original claimRef.
	for _, retained := range []fleetDMRetainedClaim{stage, original} {
		if err := c.releaseFleetDMRetainedClaim(ctx, record, retained); err != nil {
			return err
		}
	}
	record.Phase = "claims-released"
	return c.advanceFleetDMCutover(ctx, cm, record)
}

func (c client) releaseFleetDMRetainedClaim(ctx context.Context, record fleetDMCutoverRecord, retained fleetDMRetainedClaim) error {
	if err := c.proveFleetDMRebindFences(ctx, record); err != nil {
		return err
	}
	storage, err := c.readFleetDMRebindStorage(ctx, record)
	if err != nil {
		return err
	}
	pv := storage.staged
	if retained.class == "hcloud" {
		_, stage := fleetDMRetainedClaims(record)
		if !stage.matchesPV(storage.staged) || text(storage.staged, "status", "phase") != "Released" {
			return errFleetDMClaimRebind
		}
		stagingClaim, err := c.get(ctx, "persistentvolumeclaim", fleetDMNamespace, stage.identity.Name, true)
		if err != nil || stagingClaim != nil {
			return errors.Join(err, errFleetDMClaimRebind)
		}
		pv = storage.original
	}
	if !retained.matchesPV(pv) {
		return errFleetDMClaimRebind
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", fleetDMNamespace, retained.identity.Name, true)
	if err != nil || claim != nil && benchmarkIdentity(claim) != retained.identity {
		return errors.Join(err, errFleetDMClaimRebind)
	}
	if claim != nil && value(claim, "metadata", "deletionTimestamp") == nil {
		if !retained.matchesBoundClaim(claim, pv) {
			return errFleetDMClaimRebind
		}
		path := "/api/v1/namespaces/" + fleetDMNamespace + "/persistentvolumeclaims/" + retained.identity.Name
		if err := c.deleteObserved(ctx, record.AttemptSource, path, claim); err != nil {
			return err
		}
	}
	return waitReadyWithin(ctx, 90*time.Second, func(ctx context.Context) error {
		current, err := c.get(ctx, "persistentvolumeclaim", fleetDMNamespace, retained.identity.Name, true)
		if err != nil || current != nil {
			return errors.Join(err, errFleetDMClaimRebind)
		}
		pv, err := c.get(ctx, "persistentvolume", "", retained.pv.Name, false)
		if err != nil || !retained.matchesPV(pv) || text(pv, "status", "phase") != "Released" {
			return errors.Join(err, errFleetDMClaimRebind)
		}
		return nil
	})
}

func (c client) createFleetDMReplacementClaim(ctx context.Context, cm object) error {
	record, err := readFleetDMCutoverRecord(cm)
	if err != nil || c.context != "admin@prod" || (record.Phase != "claims-released" && record.Phase != "replacement-requested") {
		return errors.Join(err, errFleetDMCutoverJournal)
	}
	if err := c.proveFleetDMRebindFences(ctx, record); err != nil {
		return err
	}
	storage, err := c.readFleetDMRebindStorage(ctx, record)
	if err != nil {
		return err
	}
	plan := fleetDMClaimRebind{Source: record.Witness.Original, Stage: record.Witness.Stage}
	desired, err := plan.replacementClaim(storage.helm, storage.controller, storage.original, storage.staged, storage.backend)
	if err != nil {
		return err
	}
	stagingClaim, err := c.get(ctx, "persistentvolumeclaim", fleetDMNamespace, record.Witness.Stage.Claim.Name, true)
	if err != nil || stagingClaim != nil {
		return errors.Join(err, errFleetDMClaimRebind)
	}
	valueObject(desired, "metadata")["annotations"] = object{fleetDMCopyOwner: record.Run + ":" + record.Source}
	claim, err := c.get(ctx, "persistentvolumeclaim", fleetDMNamespace, fleetDMMySQLClaim, true)
	if err != nil {
		return err
	}
	if record.Phase == "claims-released" {
		if claim != nil {
			return errFleetDMClaimRebind
		}
		record.Phase = "replacement-requested"
		if err := c.advanceFleetDMCutover(ctx, cm, record); err != nil {
			return err
		}
	}
	if claim == nil {
		claim, err = c.create(ctx, record.AttemptSource, desired)
		if err != nil {
			return err
		}
	}
	if !fleetDMReplacementMatches(record, claim, desired) {
		return errFleetDMClaimRebind
	}
	pending, err := c.get(ctx, "configmap", fleetDMCutoverJournalNamespace, fleetDMCutoverJournalName, false)
	actual, decodeErr := readFleetDMCutoverRecord(pending)
	if err != nil || decodeErr != nil || benchmarkIdentity(pending) != benchmarkIdentity(cm) || actual != record {
		return errors.Join(err, decodeErr, errFleetDMCutoverJournal)
	}
	record.Rebind.Claim, record.Phase = benchmarkIdentity(claim), "replacement-created"
	return c.advanceFleetDMCutover(ctx, pending, record)
}

func fleetDMReplacementMatches(record fleetDMCutoverRecord, claim, desired object) bool {
	identity := benchmarkIdentity(claim)
	return recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", fleetDMNamespace) &&
		stageResourceMatches(identity, fleetDMMySQLClaim, fleetDMNamespace) &&
		identity.UID != record.Witness.Original.Volume.ClaimUID && identity.UID != record.Witness.Stage.Claim.UID &&
		text(claim, "metadata", "annotations", fleetDMCopyOwner) == record.Run+":"+record.Source &&
		absentOrEmptyArray(value(claim, "metadata", "ownerReferences")) && reflect.DeepEqual(value(claim, "spec"), value(desired, "spec"))
}

func (c client) proveFleetDMRebindFences(ctx context.Context, record fleetDMCutoverRecord) error {
	if _, err := c.readAndProveFleetDMCopyFence(ctx, record, nil); err != nil {
		return err
	}
	return c.verifyFleetDMRebindFence(ctx, record)
}
