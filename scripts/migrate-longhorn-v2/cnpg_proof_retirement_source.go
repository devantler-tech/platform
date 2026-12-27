package main

import (
	"context"
	"errors"
	"time"
)

var errCNPGProofRetirementArchive = errors.New("the retired credential, serving database or recovered backup identity is unverified")

func readCNPGProofRetirementArchive(ctx context.Context, c client, record cnpgProofRecord) error {
	if record.Cleaned || record.Phase != cnpgArchiveCredentialRetired || validateCNPGRestoreReceipt(record) != nil {
		return errCNPGProofRetirementArchive
	}
	source := record.Plan.Source
	storeName := record.Target
	if record.Target == "wedding-db" {
		storeName = "wedding-db-dedicated"
	}
	backupName := "longhorn-v2-proof-" + record.Target + "-" + record.Run
	if !knownCNPGArchiveSource(source.Namespace, record.Target) || source.Cluster != record.Target ||
		source.Store != storeName || record.Backup.Name != backupName || !validCanonicalRunID(record.Run) {
		return errCNPGProofRetirementArchive
	}
	cluster, err := c.get(ctx, "cluster.postgresql.cnpg.io", source.Namespace, record.Target, false)
	if err != nil {
		return err
	}
	store, err := c.get(ctx, "objectstores.barmancloud.cnpg.io", source.Namespace, storeName, false)
	if err != nil {
		return err
	}
	backup, err := c.get(ctx, "backups.postgresql.cnpg.io", source.Namespace, backupName, false)
	if err != nil {
		return err
	}
	if !cnpgProofBackupStillRetained(store, backup, time.Now()) {
		return errCNPGProofRetirementArchive
	}
	return verifyCNPGProofRetirementArchive(record, cluster, store, backup)
}

func cnpgProofBackupStillRetained(store, backup object, now time.Time) bool {
	stopped, err := time.Parse(time.RFC3339, text(backup, "status", "stoppedAt"))
	// The archives kept 30 days until devantler-tech/cloudflare#211 shortened them to 21.
	days, known := map[string]int{"30d": 30, "21d": 21}[text(store, "spec", "retentionPolicy")]

	return err == nil && known && !stopped.After(now) && now.Before(stopped.AddDate(0, 0, days))
}

// Verify the original production lineage and the backup the isolated proof
// actually recovered. Claim and runtime ownership require separate checks.
func verifyCNPGProofRetirementArchive(record cnpgProofRecord, cluster, store, backup object) error {
	if record.Cleaned || record.Phase != cnpgArchiveCredentialRetired || validateCNPGRestoreReceipt(record) != nil {
		return errCNPGProofRetirementArchive
	}
	source := record.Plan.Source
	instances, known := nativeObservationUint(value(cluster, "spec", "instances"))
	ready, readyKnown := nativeObservationUint(value(cluster, "status", "readyInstances"))
	primary := text(cluster, "status", "currentPrimary")
	if !recoveredNativeObject(cluster, "postgresql.cnpg.io/v1", "Cluster", source.Namespace) ||
		source.Cluster != record.Target || text(cluster, "metadata", "name") != source.Cluster ||
		text(cluster, "metadata", "uid") != source.ClusterUID || source.ClusterUID != record.Archive.ClusterUID ||
		text(cluster, "spec", "storage", "storageClass") != "longhorn-v2" ||
		!known || !readyKnown || instances == 0 || ready != instances || primary == "" ||
		text(cluster, "status", "targetPrimary") != primary ||
		!cnpgCondition(cluster, "Ready") || !cnpgCondition(cluster, "ContinuousArchiving") {
		return errCNPGProofRetirementArchive
	}
	if !recoveredNativeObject(store, "barmancloud.cnpg.io/v1", "ObjectStore", source.Namespace) ||
		text(store, "metadata", "name") != source.Store ||
		text(store, "metadata", "uid") != source.StoreUID || source.StoreUID != record.Archive.StoreUID ||
		text(store, "spec", "configuration", "endpointURL") != source.Endpoint ||
		text(store, "spec", "configuration", "destinationPath") != source.Destination ||
		source.Endpoint != record.Archive.Endpoint || source.Destination != record.Archive.Destination {
		return errCNPGProofRetirementArchive
	}
	if !recoveredNativeObject(backup, "postgresql.cnpg.io/v1", "Backup", source.Namespace) ||
		benchmarkIdentity(backup) != record.Backup ||
		text(backup, "metadata", "labels", "storage.platform.devantler.tech/recovery-run") != record.Run ||
		text(backup, "metadata", "labels", "app.kubernetes.io/managed-by") != "github-actions" ||
		text(backup, "spec", "cluster", "name") != source.Cluster ||
		text(backup, "spec", "method") != "plugin" ||
		text(backup, "spec", "pluginConfiguration", "name") != "barman-cloud.cloudnative-pg.io" ||
		text(backup, "status", "pluginMetadata", "name") != "barman-cloud.cloudnative-pg.io" ||
		text(backup, "status", "pluginMetadata", "clusterUID") != source.ClusterUID ||
		!recoveryBackupID.MatchString(source.BackupID) || text(backup, "status", "backupId") != source.BackupID ||
		verifyCNPGBackupBarrier(backup, record.Plan.Barrier) != nil {
		return errCNPGProofRetirementArchive
	}
	return nil
}
