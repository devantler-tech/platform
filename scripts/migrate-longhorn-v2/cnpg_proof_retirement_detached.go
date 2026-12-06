package main

import (
	"context"
	"errors"
	"strconv"

	kresource "k8s.io/apimachinery/pkg/api/resource"
)

func readDetachedCNPGProof(ctx context.Context, c client, record cnpgProofRecord, reclaim string) (cnpgProofRetirementStorage, error) {
	storage, err := readCNPGProofRetirementStorage(ctx, c, record, reclaim)
	if err != nil || !cnpgProofHibernated(storage.cluster) {
		return storage, errors.Join(err, errCNPGProofRetirementStorage)
	}
	ids := record.RestoreReceipt
	pods, err := c.list(ctx, "pods", ids.Claim.Namespace)
	if err != nil || len(pods) != 0 {
		return storage, errCNPGProofRetirementStorage
	}
	pvs, err := c.list(ctx, "persistentvolumes", "")
	if err != nil {
		return storage, err
	}
	claims, err := c.list(ctx, "persistentvolumeclaims", "*")
	if err != nil || !exclusiveCNPGProofReferences(storage, ids, pvs, claims) {
		return storage, errCNPGProofRetirementStorage
	}
	if err := c.verifyV2StageHasNoCSIAttachment(ctx, ids.PV.Name, ids.Volume.Name, errCNPGProofRetirementStorage); err != nil {
		return storage, err
	}
	size, err := kresource.ParseQuantity(record.Plan.Source.Size)
	if err != nil || size.Value() <= 0 {
		return storage, errCNPGProofRetirementStorage
	}
	backend, err := c.readIdleV2StageBackend(ctx, ids.Volume, strconv.FormatInt(size.Value(), 10), errCNPGProofRetirementStorage)
	if err != nil {
		return storage, err
	}
	attachments, err := c.list(ctx, "volumeattachments.longhorn.io", ids.Volume.Namespace)
	if err != nil {
		return storage, err
	}
	engines, err := c.list(ctx, "engines.longhorn.io", ids.Volume.Namespace)
	if err != nil {
		return storage, err
	}
	frontends, err := c.list(ctx, "enginefrontends.longhorn.io", ids.Volume.Namespace)
	if err != nil || verifyRecoveredBenchmarkDetached(backend, attachments, engines, frontends) != nil {
		return storage, errCNPGProofRetirementStorage
	}
	replicas, err := c.list(ctx, "replicas.longhorn.io", ids.Volume.Namespace)
	if err != nil || !recoveredStorageInventory(replicas, "longhorn.io/v1beta2", "Replica", ids.Volume.Namespace) ||
		!healthyStoppedV2Copies(backend, replicas, record.Storage.Disks) {
		return storage, errCNPGProofRetirementStorage
	}
	return storage, nil
}

func exclusiveCNPGProofReferences(storage cnpgProofRetirementStorage, ids *cnpgArchiveProofReceipt, pvs, claims []object) bool {
	if !recoveredStorageInventory(pvs, "v1", "PersistentVolume", "") || len(claims) == 0 {
		return false
	}
	pvCount, claimCount := 0, 0
	for _, pv := range pvs {
		id := benchmarkIdentity(pv)
		if id == ids.PV && text(pv, "metadata", "resourceVersion") == text(storage.pv, "metadata", "resourceVersion") {
			pvCount++
		} else if id.Name == ids.PV.Name || id.UID == ids.PV.UID ||
			text(pv, "spec", "csi", "volumeHandle") == ids.Volume.Name || text(pv, "spec", "claimRef", "uid") == ids.Claim.UID ||
			(text(pv, "spec", "claimRef", "namespace") == ids.Claim.Namespace && text(pv, "spec", "claimRef", "name") == ids.Claim.Name) {
			return false
		}
	}
	for _, claim := range claims {
		id := benchmarkIdentity(claim)
		if id.Namespace == "" || id.UID == "" || id.Name == "" {
			return false
		}
		if id == ids.Claim && text(claim, "metadata", "resourceVersion") == text(storage.claim, "metadata", "resourceVersion") {
			claimCount++
		} else if id.Namespace == ids.Claim.Namespace || id.UID == ids.Claim.UID ||
			text(claim, "spec", "volumeName") == ids.PV.Name {
			return false
		}
	}
	return pvCount == 1 && claimCount == 1
}
