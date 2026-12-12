package main

import (
	"context"
	"errors"
)

var errCNPGProofRetirementStorage = errors.New("the isolated database recovery storage binding is unverified")

type cnpgProofRetirementStorage struct {
	namespace, cluster, claim, pv object
}

func readCNPGProofRetirementStorage(ctx context.Context, c client, record cnpgProofRecord, reclaimPolicy string) (cnpgProofRetirementStorage, error) {
	var storage cnpgProofRetirementStorage
	if record.Cleaned || record.Phase != cnpgArchiveCredentialRetired || validateCNPGRestoreReceipt(record) != nil {
		return storage, errCNPGProofRetirementStorage
	}
	receipts := record.RestoreReceipt
	ns := record.Resources["Namespace"].Name
	var err error
	storage.namespace, err = c.get(ctx, "namespace", "", ns, false)
	if err != nil {
		return storage, err
	}
	storage.cluster, err = c.get(ctx, "clusters.postgresql.cnpg.io", ns, receipts.Cluster.Name, false)
	if err != nil {
		return storage, err
	}
	storage.claim, err = c.get(ctx, "persistentvolumeclaim", ns, receipts.Claim.Name, false)
	if err != nil {
		return storage, err
	}
	storage.pv, err = c.get(ctx, "persistentvolume", "", receipts.PV.Name, false)
	if err != nil {
		return storage, err
	}
	return storage, verifyCNPGProofRetirementStorage(record, storage.namespace, storage.cluster, storage.claim, storage.pv, reclaimPolicy)
}

// Verify only identities retained across shutdown and CSI reclaim. Terminal
// workflow evidence, engine detachment and admission fences remain separate.
func verifyCNPGProofRetirementStorage(record cnpgProofRecord, namespace, cluster, claim, pv object, reclaimPolicy string) error {
	if record.Cleaned || record.Phase != cnpgArchiveCredentialRetired || validateCNPGRestoreReceipt(record) != nil ||
		(reclaimPolicy != "Retain" && reclaimPolicy != "Delete") {
		return errCNPGProofRetirementStorage
	}
	receipts := record.RestoreReceipt
	ns := record.Resources["Namespace"]
	if !recoveredNativeObject(namespace, "v1", "Namespace", "") || benchmarkIdentity(namespace) != ns ||
		text(namespace, "metadata", "labels", "app.kubernetes.io/managed-by") != "github-actions" ||
		text(namespace, "metadata", "labels", "pod-security.kubernetes.io/enforce") != "restricted" ||
		text(namespace, "metadata", "labels", "storage.platform.devantler.tech/recovery-run") != record.Run ||
		text(namespace, "status", "phase") != "Active" {
		return errCNPGProofRetirementStorage
	}
	if !recoveredNativeObject(cluster, "postgresql.cnpg.io/v1", "Cluster", ns.Name) ||
		benchmarkIdentity(cluster) != receipts.Cluster || receipts.Cluster.UID == record.Plan.Source.ClusterUID ||
		text(cluster, "spec", "storage", "storageClass") != "longhorn-v2" ||
		text(cluster, "spec", "storage", "size") != record.Plan.Source.Size {
		return errCNPGProofRetirementStorage
	}
	if !recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", ns.Name) || benchmarkIdentity(claim) != receipts.Claim ||
		!cnpgOwned(claim, cluster) || !providerRWOFilesystem(claim) ||
		text(claim, "status", "phase") != "Bound" || text(claim, "spec", "storageClassName") != "longhorn-v2" ||
		text(claim, "spec", "volumeName") != receipts.PV.Name ||
		text(claim, "spec", "resources", "requests", "storage") != record.Plan.Source.Size ||
		text(claim, "status", "capacity", "storage") != record.Plan.Source.Size ||
		value(claim, "spec", "dataSource") != nil || value(claim, "spec", "dataSourceRef") != nil {
		return errCNPGProofRetirementStorage
	}
	if !recoveredNativeObject(pv, "v1", "PersistentVolume", "") || benchmarkIdentity(pv) != receipts.PV ||
		!providerRWOFilesystem(pv) || text(pv, "status", "phase") != "Bound" ||
		text(pv, "spec", "capacity", "storage") != record.Plan.Source.Size ||
		text(pv, "spec", "storageClassName") != "longhorn-v2" ||
		text(pv, "spec", "persistentVolumeReclaimPolicy") != reclaimPolicy ||
		text(pv, "spec", "claimRef", "namespace") != ns.Name ||
		text(pv, "spec", "claimRef", "name") != receipts.Claim.Name || text(pv, "spec", "claimRef", "uid") != receipts.Claim.UID ||
		text(pv, "spec", "csi", "driver") != "driver.longhorn.io" ||
		text(pv, "spec", "csi", "volumeHandle") != receipts.Volume.Name {
		return errCNPGProofRetirementStorage
	}
	return nil
}
