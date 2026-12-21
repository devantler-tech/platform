package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"
)

const (
	backupHistoricalRootOperation = "backup-longhorn-v1-root-snapshot"
	historicalRootBackupLabel     = "storage.platform.devantler.tech/historical-root-backup-run"
	historicalRootBackupReader    = "historical-root-backup-reader"
	historicalRootBackupOptIn     = "backup.velero.io/backup-volumes"
	historicalRootBackupTTL       = "336h0m0s"
)

var errHistoricalRootBackup = errors.New("retained Longhorn snapshot offsite backup is unverified")

func historicalRootBackupAssets(a releasedV1ArchiveAssets, run string) (object, object) {
	a.node = historicalRootRestoreWorker
	pod := historicalRootMountPod(a, historicalRootBackupReader+"-"+run, true)
	labels := valueObject(pod, "metadata", "labels")
	delete(labels, "velero.io/exclude-from-backup")
	labels[historicalRootBackupLabel] = run
	valueObject(pod, "metadata", "annotations")[historicalRootBackupOptIn] = "data"
	valueObject(pod, "spec")["activeDeadlineSeconds"] = float64(2700)
	backup := object{
		"apiVersion": "velero.io/v1", "kind": "Backup",
		"metadata": object{"name": "longhorn-historical-root-" + run, "namespace": "velero",
			"labels": object{historicalRootBackupLabel: run}},
		"spec": object{
			"includedNamespaces": []any{a.scope()}, "includedResources": []any{"pods"}, "includeClusterResources": false,
			"labelSelector":   object{"matchLabels": object{historicalRootBackupLabel: run}},
			"storageLocation": "default", "snapshotVolumes": false, "snapshotMoveData": false, "defaultVolumesToFsBackup": false,
			"ttl": historicalRootBackupTTL, "itemOperationTimeout": "20m0s",
		},
	}
	return pod, backup
}

func historicalRootBackupMatches(backup, expected object) bool {
	if !recoveredNativeObject(backup, "velero.io/v1", "Backup", "velero") ||
		text(backup, "metadata", "name") != text(expected, "metadata", "name") ||
		text(backup, "metadata", "labels", historicalRootBackupLabel) != text(expected, "metadata", "labels", historicalRootBackupLabel) {
		return false
	}
	for k, want := range valueObject(expected, "spec") {
		if !reflect.DeepEqual(value(backup, "spec", k), want) {
			return false
		}
	}
	for _, k := range []string{"orLabelSelectors", "hooks", "resourcePolicy", "orderedResources", "volumeSnapshotLocations", "datamover"} {
		if value(backup, "spec", k) != nil {
			return false
		}
	}
	return true
}

func runHistoricalRootBackup(ctx context.Context, c client, run, source string, input historicalRootArchiveInput) error {
	if c.context != "admin@prod" || !validBenchmarkOwner(run, source) || run == input.Run || !validFleetDMAppliedDigest(input.Artifact) {
		return errHistoricalRootBackup
	}
	ctx, cancel := context.WithTimeout(ctx, 40*time.Minute)
	defer cancel()
	published, err := readHistoricalRootPublishedArchive(ctx, c, source, input.Run, input.Source)
	if err != nil {
		return err
	}
	d := published.Destination
	if err := d.detached(ctx, c); err != nil {
		return err
	}
	capacity, err := (temporaryV2Activation{c: c, source: source, owner: run, pools: c.inventoryPools}).observeRecoveryStorage(ctx, nil)
	if err != nil {
		return err
	}
	d.Disks = capacity.Disks
	location, locationSpec, err := c.readRustFSBackupLocation(ctx, time.Now())
	if err != nil {
		return err
	}
	checkBackupInputs := func(ctx context.Context) error {
		seen, spec, err := c.readRustFSBackupLocation(ctx, time.Now())
		if err != nil || seen != location || spec != locationSpec || sourceCurrent(ctx, c.run, source) != nil ||
			c.verifyStorageMigrationRelease(ctx, input.Artifact) != nil {
			return errHistoricalRootBackup
		}
		publication, err := c.get(ctx, "configmap", published.Publication.Namespace, published.Publication.Name, false)
		if err != nil || benchmarkIdentity(publication) != published.Publication || value(publication, "immutable") != true {
			return errHistoricalRootBackup
		}
		list, err := c.list(ctx, "backups.velero.io", "velero")
		if err != nil || !settledActualBudgetBackupWindow(list) {
			return errHistoricalRootBackup
		}
		return nil
	}
	if err := checkBackupInputs(ctx); err != nil {
		return err
	}
	if err := verifyKeeperCopyHostname(ctx, c, historicalRootRestoreWorker); err != nil {
		return err
	}
	desiredPod, desiredBackup := historicalRootBackupAssets(d.Assets, run)
	intent, err := reserveHistoricalRootOffsite(ctx, c, published, run, source, desiredPod, desiredBackup)
	if err != nil {
		return err
	}
	mounted, err := c.create(ctx, source, desiredPod)
	podID := benchmarkIdentity(mounted)
	if err != nil || !stageResourceMatches(podID, historicalRootBackupReader+"-"+run, d.Assets.scope()) {
		return errHistoricalRootBackup
	}
	observe := func(ctx context.Context) error {
		_, err := d.observeMount(ctx, c, published.Proof, historicalRootRestoreWorker, desiredPod, podID)
		if err != nil {
			return err
		}
		pod, err := c.get(ctx, "pod", podID.Namespace, podID.Name, false)
		if err != nil || benchmarkIdentity(pod) != podID || text(pod, "metadata", "annotations", historicalRootBackupOptIn) != "data" {
			return errHistoricalRootBackup
		}
		return nil
	}
	if err := waitReadyWithin(ctx, 4*time.Minute, observe); err != nil {
		return err
	}
	if err := runHistoricalRootPayload(ctx, c, podID, published.Proof, "verify", "REOPENED"); err != nil {
		return err
	}
	if err := observe(ctx); err != nil {
		return err
	}
	if err := checkBackupInputs(ctx); err != nil {
		return err
	}
	backup, err := c.create(ctx, source, desiredBackup)
	if err != nil || !historicalRootBackupMatches(backup, desiredBackup) {
		return errHistoricalRootBackup
	}
	receipt, err := waitHistoricalRootBackup(ctx, c, desiredBackup, benchmarkIdentity(backup), d.Claim, podID, location, locationSpec)
	if err != nil {
		return err
	}
	if err := observe(ctx); err != nil {
		return err
	}
	if err := runHistoricalRootPayload(ctx, c, podID, published.Proof, "verify", "REOPENED"); err != nil {
		return err
	}
	if err := c.removeReleasedV1ArchivePod(ctx, d.Assets, source, podID); err != nil {
		return err
	}
	if err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error { return d.detached(ctx, c) }); err != nil {
		return err
	}
	if err := checkBackupInputs(ctx); err != nil {
		return err
	}
	if err := recordHistoricalRootOffsite(ctx, c, published, run, source, intent, podID, receipt); err != nil {
		return err
	}
	fmt.Printf("HISTORICAL_ROOT_ARCHIVE=OFFSITE engine=v2 uploader=KOPIA run=%s binding_sha256=%s\n", run, published.Proof.Binding)
	return nil
}

func reserveHistoricalRootOffsite(ctx context.Context, c client, published historicalRootPublishedArchive,
	run, source string, pod, backup object,
) (benchmarkResource, error) {
	var zero benchmarkResource
	a := published.Destination.Assets
	name := "historical-root-offsite-intent"
	desired := object{"apiVersion": "v1", "kind": "ConfigMap", "metadata": a.metadata(name), "immutable": true,
		"data": object{"binding": published.Proof.Binding, "publication-receipt-uid": published.Publication.UID,
			"workflow-run": run, "source": source, "reader-name": text(pod, "metadata", "name"), "backup-name": text(backup, "metadata", "name")}}
	current, err := c.get(ctx, "configmap", a.scope(), name, true)
	if err != nil || current != nil {
		return zero, errHistoricalRootBackup
	}
	created, err := c.create(ctx, source, desired)
	if err != nil {
		return zero, errHistoricalRootBackup
	}
	seen, err := c.get(ctx, "configmap", a.scope(), name, false)
	if err != nil || benchmarkIdentity(seen) != benchmarkIdentity(created) || !historicalRootReopenedMatches(seen, desired) {
		return zero, errHistoricalRootBackup
	}
	return benchmarkIdentity(seen), nil
}

func waitHistoricalRootBackup(ctx context.Context, c client, desired object, backupID, claimID, podID, location benchmarkResource,
	locationSpec string,
) (rustFSBackupReceipt, error) {
	var receipt rustFSBackupReceipt
	err := waitReadyWithin(ctx, 20*time.Minute, func(ctx context.Context) error {
		var err error
		receipt, err = qualifyHistoricalRootBackup(ctx, c, desired, backupID, claimID, podID, location, locationSpec)
		return err
	})
	if err != nil {
		return rustFSBackupReceipt{}, err
	}
	return receipt, nil
}

func qualifyHistoricalRootBackup(ctx context.Context, c client, desired object, backupID, claimID, podID, location benchmarkResource,
	locationSpec string,
) (rustFSBackupReceipt, error) {
	var zero rustFSBackupReceipt
	parent, err := c.get(ctx, "backups.velero.io", "velero", backupID.Name, false)
	if err != nil || benchmarkIdentity(parent) != backupID || !historicalRootBackupMatches(parent, desired) || actualBudgetBackupFailed(parent) {
		return zero, errors.Join(errReadinessTerminal, errHistoricalRootBackup)
	}
	if err := cleanVeleroResult(parent); err != nil {
		return zero, errHistoricalRootBackup
	}
	children, err := c.list(ctx, "podvolumebackups.velero.io", "velero")
	if err != nil || !recoveredStorageInventory(children, "velero.io/v1", "PodVolumeBackup", "velero") {
		return zero, errHistoricalRootBackup
	}
	selected := openBaoAuditBackupTransfers(parent, children)
	if len(selected) != 1 {
		return zero, errors.Join(errReadinessTerminal, errHistoricalRootBackup)
	}
	transfer := selected[0]
	if text(transfer, "spec", "pod", "uid") != podID.UID || text(transfer, "spec", "pod", "name") != podID.Name ||
		text(transfer, "spec", "pod", "namespace") != podID.Namespace || text(transfer, "spec", "node") != historicalRootRestoreWorker {
		return zero, errors.Join(errReadinessTerminal, errHistoricalRootBackup)
	}
	repositories, err := c.list(ctx, "backuprepositories.velero.io", "velero")
	if err != nil || !recoveredStorageInventory(repositories, "velero.io/v1", "BackupRepository", "velero") {
		return zero, errHistoricalRootBackup
	}
	var repo object
	for _, candidate := range repositories {
		if text(candidate, "spec", "volumeNamespace") != claimID.Namespace ||
			text(candidate, "spec", "backupStorageLocation") != "default" || text(candidate, "spec", "repositoryType") != "kopia" {
			continue
		}
		if repo != nil || !readyFilesystemBackupRepository(candidate, claimID.Namespace) {
			return zero, errHistoricalRootBackup
		}
		repo = candidate
	}
	seen, spec, err := c.readRustFSBackupLocation(ctx, time.Now())
	if err != nil || seen != location || spec != locationSpec {
		return zero, errHistoricalRootBackup
	}
	return qualifyFilesystemBackup(claimID, historicalRootBackupReader, transfer, parent, repo, location,
		locationSpec, historicalRootArchiveBytes, time.Now())
}

func recordHistoricalRootOffsite(ctx context.Context, c client, published historicalRootPublishedArchive,
	run, source string, intent, pod benchmarkResource, receipt rustFSBackupReceipt,
) error {
	raw, err := json.Marshal(receipt)
	if err != nil {
		return errHistoricalRootBackup
	}
	a := published.Destination.Assets
	seenIntent, err := c.get(ctx, "configmap", a.scope(), intent.Name, false)
	if err != nil || benchmarkIdentity(seenIntent) != intent || value(seenIntent, "immutable") != true {
		return errHistoricalRootBackup
	}
	name := "historical-root-offsite-" + run
	desired := object{"apiVersion": "v1", "kind": "ConfigMap", "metadata": a.metadata(name), "immutable": true,
		"data": object{"binding": published.Proof.Binding, "digest": published.Proof.Digest,
			"publication-receipt-uid": published.Publication.UID, "workflow-run": run, "source": source,
			"publication-run": published.Run, "publication-source": published.Source,
			"intent-uid": intent.UID, "reader-name": pod.Name, "reader-uid": pod.UID, "backup": string(raw)}}
	created, writeErr := c.create(ctx, source, desired)
	seen, err := c.get(ctx, "configmap", a.scope(), name, false)
	if err != nil || !historicalRootReopenedMatches(seen, desired) ||
		created != nil && benchmarkIdentity(seen) != benchmarkIdentity(created) {
		return errors.Join(err, writeErr, errHistoricalRootBackup)
	}
	return nil
}
