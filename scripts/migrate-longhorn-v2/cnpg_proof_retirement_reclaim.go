package main

import (
	"context"
	"errors"
	"reflect"
	"slices"
)

func (r *cnpgProofRetirement) prepareCSIReclaim(ctx context.Context, policies []object) error {
	record := r.scope.record
	id := record.RestoreReceipt.PV
	pv, err := r.c.get(ctx, "persistentvolume", "", id.Name, false)
	if err != nil || benchmarkIdentity(pv) != id {
		return errCNPGProofRetirementStorage
	}
	reclaim := text(pv, "spec", "persistentVolumeReclaimPolicy")
	storage, err := readDetachedCNPGProof(ctx, r.c, record, reclaim)
	if err != nil {
		return err
	}
	if reclaim == "Retain" {
		fresh, err := r.qualifyReclaimWrite(ctx, policies, storage, "Retain")
		if err != nil {
			return err
		}
		if err := r.c.patch(ctx, "persistentvolume", "", fresh.pv,
			object{"op": "test", "path": "/spec/persistentVolumeReclaimPolicy", "value": "Retain"},
			object{"op": "replace", "path": "/spec/persistentVolumeReclaimPolicy", "value": "Delete"}); err != nil {
			return err
		}
	}
	if err := waitReady(ctx, func(ctx context.Context) error {
		after, err := readDetachedCNPGProof(ctx, r.c, record, "Delete")
		before := nativeRestoreDetachedObservation{PV: storage.pv, Claim: storage.claim}
		if err != nil || !nativeRestoreCSIReclaimReady(before, nativeRestoreDetachedObservation{PV: after.pv, Claim: after.claim}) {
			return errCNPGProofRetirementStorage
		}
		return nil
	}); err != nil {
		return err
	}
	return r.advancePhase(ctx, cnpgProofStorageRemovalRequested)
}

func (r cnpgProofRetirement) qualifyReclaimWrite(ctx context.Context, policies []object, before cnpgProofRetirementStorage, policy string) (cnpgProofRetirementStorage, error) {
	var zero cnpgProofRetirementStorage
	proof, err := r.proveProofRetirementFences(ctx, policies, before)
	if err != nil {
		return zero, err
	}
	if err := r.guardRetireWrite(ctx); err != nil {
		return zero, err
	}
	// Recheck references that may have appeared while the policies were propagating.
	fresh, err := readDetachedCNPGProof(ctx, r.c, r.scope.record, policy)
	if err != nil || !reflect.DeepEqual(value(before.pv, "spec"), value(fresh.pv, "spec")) ||
		!reflect.DeepEqual(value(before.claim, "spec"), value(fresh.claim, "spec")) {
		return zero, errCNPGProofRetirementStorage
	}
	if err := r.rebindProofRetirementFences(ctx, policies, proof); err != nil {
		return zero, err
	}
	return fresh, r.checkProof(ctx, r.progress.Source)
}

func (r *cnpgProofRetirement) removeIsolatedClaim(ctx context.Context, policies []object) error {
	record := r.scope.record
	id := record.RestoreReceipt.Claim
	claim, err := r.c.get(ctx, "persistentvolumeclaim", id.Namespace, id.Name, true)
	if err != nil || claim != nil && benchmarkIdentity(claim) != id {
		return errCNPGProofRetirementStorage
	}
	if claim != nil && value(claim, "metadata", "deletionTimestamp") == nil {
		storage, err := readDetachedCNPGProof(ctx, r.c, record, "Delete")
		if err != nil {
			return err
		}
		fresh, err := r.qualifyReclaimWrite(ctx, policies, storage, "Delete")
		if err != nil {
			return err
		}
		finalizers, _ := value(fresh.pv, "metadata", "finalizers").([]any)
		if !slices.Contains(finalizers, any(csiReclaimFinalizer)) {
			return errCNPGProofRetirementStorage
		}
		path := "/api/v1/namespaces/" + id.Namespace + "/persistentvolumeclaims/" + id.Name
		if err := r.c.deleteObserved(ctx, r.progress.Source, path, fresh.claim); err != nil {
			return err
		}
	}
	return waitReady(ctx, r.verifyStorageRemoved)
}

func (r cnpgProofRetirement) verifyStorageRemoved(ctx context.Context) error {
	ids := r.scope.record.RestoreReceipt
	ns := ids.Claim.Namespace
	for _, query := range []struct{ kind, namespace, name string }{
		{"persistentvolumeclaim", ns, ids.Claim.Name},
		{"persistentvolume", "", ids.PV.Name},
		{"volumes.longhorn.io", ids.Volume.Namespace, ids.Volume.Name},
		{"volumeattachments.longhorn.io", ids.Volume.Namespace, ids.Volume.Name},
		{"pod", ns, ids.Consumer.Name},
	} {
		o, err := r.c.get(ctx, query.kind, query.namespace, query.name, true)
		if err != nil || o != nil {
			return errCNPGProofRetirementStorage
		}
	}
	for _, query := range []struct{ kind, association string }{
		{"replicas.longhorn.io", "volumeName"},
		{"engines.longhorn.io", "volumeName"},
		{"enginefrontends.longhorn.io", "volumeName"},
		{"volumeattachments.longhorn.io", "volume"},
	} {
		rows, err := r.c.list(ctx, query.kind, ids.Volume.Namespace)
		if err != nil {
			return err
		}
		for _, row := range rows {
			association := text(row, "spec", query.association)
			if association == "" || association == ids.Volume.Name {
				return errCNPGProofRetirementStorage
			}
		}
	}
	for _, kind := range []string{"pods", "persistentvolumeclaims"} {
		rows, err := r.c.list(ctx, kind, ns)
		if err != nil || len(rows) != 0 {
			return errors.Join(err, errCNPGProofRetirementStorage)
		}
	}
	pvs, err := r.c.list(ctx, "persistentvolumes", "")
	if err != nil || !recoveredStorageInventory(pvs, "v1", "PersistentVolume", "") {
		return errCNPGProofRetirementStorage
	}
	for _, pv := range pvs {
		if text(pv, "spec", "csi", "volumeHandle") == ids.Volume.Name ||
			text(pv, "spec", "claimRef", "uid") == ids.Claim.UID ||
			(text(pv, "spec", "claimRef", "namespace") == ns && text(pv, "spec", "claimRef", "name") == ids.Claim.Name) {
			return errCNPGProofRetirementStorage
		}
	}
	return r.c.verifyV2StageHasNoCSIAttachment(ctx, ids.PV.Name, ids.Volume.Name, errCNPGProofRetirementStorage)
}
