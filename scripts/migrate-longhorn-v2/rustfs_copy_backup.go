package main

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"
)

var (
	errRustFSBackup = errors.New("RustFS retained source has no qualified recent offsite transfer")
	rustFSSnapshot  = regexp.MustCompile(`^[a-f0-9]{32,64}$`)
)

type rustFSBackupReceipt struct {
	Transfer, Parent, Repository benchmarkResource
	RepositorySpec, Snapshot     string
	Bytes                        uint64
}

func (b rustFSBackupReceipt) valid() bool {
	return stageResourceMatches(b.Transfer, b.Transfer.Name, "velero") &&
		stageResourceMatches(b.Parent, b.Parent.Name, "velero") &&
		stageResourceMatches(b.Repository, b.Repository.Name, "velero") &&
		retentionDigest.MatchString(b.RepositorySpec) && rustFSSnapshot.MatchString(b.Snapshot) &&
		b.Bytes > 0 && b.Bytes <= 10<<30
}

func (c client) rustFSSelectBackup(ctx context.Context, original benchmarkResource, expected rustFSBackupReceipt, now time.Time) (rustFSBackupReceipt, error) {
	var zero rustFSBackupReceipt
	transfers, err := c.list(ctx, "podvolumebackups.velero.io", "velero")
	if err != nil {
		return zero, errRustFSBackup
	}
	var selected object
	var latest time.Time
	tiedLatest := false
	for _, transfer := range transfers {
		if text(transfer, "metadata", "labels", "velero.io/pvc-uid") != original.UID ||
			text(transfer, "status", "phase") != "Completed" ||
			text(transfer, "spec", "backupStorageLocation") != "default" || text(transfer, "spec", "uploaderType") != "kopia" ||
			(expected != zero && benchmarkIdentity(transfer) != expected.Transfer) {
			continue
		}
		completed, err := time.Parse(time.RFC3339, text(transfer, "status", "completionTimestamp"))
		if err != nil {
			return zero, errRustFSBackup
		}
		if completed.After(latest) {
			selected, latest = transfer, completed
			tiedLatest = false
		} else if completed.Equal(latest) {
			tiedLatest = true
		}
	}
	if selected == nil || tiedLatest || latest.After(now) || now.Sub(latest) > 48*time.Hour {
		return zero, errRustFSBackup
	}
	parentName := text(selected, "metadata", "labels", "velero.io/backup-name")
	parent, err := c.get(ctx, "backups.velero.io", "velero", parentName, false)
	if err != nil {
		return zero, errRustFSBackup
	}
	repositories, err := c.list(ctx, "backuprepositories.velero.io", "velero")
	if err != nil {
		return zero, errRustFSBackup
	}
	var repository object
	for _, candidate := range repositories {
		if text(candidate, "spec", "volumeNamespace") != rustFSNamespace ||
			text(candidate, "spec", "backupStorageLocation") != "default" ||
			text(candidate, "spec", "repositoryType") != "kopia" {
			continue
		}
		if repository != nil {
			return zero, errRustFSBackup
		}
		repository = candidate
	}
	receipt, err := rustFSQualifyBackup(original, selected, parent, repository, now)
	if err != nil || expected != zero && receipt != expected {
		return zero, errRustFSBackup
	}
	return receipt, nil
}

func rustFSQualifyBackup(original benchmarkResource, transfer, parent, repo object, now time.Time) (rustFSBackupReceipt, error) {
	var zero rustFSBackupReceipt
	for kind, entity := range map[string]object{"PodVolumeBackup": transfer, "Backup": parent, "BackupRepository": repo} {
		if text(entity, "apiVersion") != "velero.io/v1" || text(entity, "kind") != kind || !seedVeleroIdentity(entity) {
			return zero, errRustFSBackup
		}
	}
	labels := valueObject(transfer, "metadata", "labels")
	pod := valueObject(transfer, "spec", "pod")
	owners, _ := value(transfer, "metadata", "ownerReferences").([]any)
	phase := text(parent, "status", "phase")
	if !stageResourceMatches(original, rustFSClaim, rustFSNamespace) || len(owners) != 1 || !controlledBy(transfer, parent) ||
		text(labels, "velero.io/pvc-uid") != original.UID ||
		text(transfer, "metadata", "annotations", "velero.io/pvc-name") != original.Name ||
		text(labels, "velero.io/backup-uid") != text(parent, "metadata", "uid") ||
		text(labels, "velero.io/backup-name") != text(parent, "metadata", "name") ||
		text(pod, "kind") != "Pod" || text(pod, "namespace") != original.Namespace ||
		!isolationUID.MatchString(text(pod, "uid")) || !kubeName.MatchString(text(pod, "name")) ||
		!strings.HasPrefix(text(pod, "name"), rustFSWorkload+"-") ||
		text(transfer, "spec", "volume") != "data" || text(transfer, "spec", "backupStorageLocation") != "default" ||
		text(transfer, "spec", "uploaderType") != "kopia" || text(transfer, "spec", "repoIdentifier") != "" ||
		text(parent, "spec", "storageLocation") != "default" || (phase != "Completed" && phase != "PartiallyFailed") ||
		cleanVeleroResult(transfer) != nil || !rustFSReadyBackupRepository(repo) {
		return zero, errRustFSBackup
	}
	start, startErr := time.Parse(time.RFC3339, text(transfer, "status", "startTimestamp"))
	end, endErr := time.Parse(time.RFC3339, text(transfer, "status", "completionTimestamp"))
	parentStart, parentStartErr := time.Parse(time.RFC3339, text(parent, "status", "startTimestamp"))
	parentEnd, parentEndErr := time.Parse(time.RFC3339, text(parent, "status", "completionTimestamp"))
	expires, expiryErr := time.Parse(time.RFC3339, text(parent, "status", "expiration"))
	if startErr != nil || endErr != nil || parentStartErr != nil || parentEndErr != nil || expiryErr != nil ||
		start.Before(parentStart) || end.Before(start) || parentEnd.Before(end) || parentEnd.After(now) || !expires.After(now.Add(time.Hour)) {
		return zero, errRustFSBackup
	}
	done, doneOK := nativeObservationUint(value(transfer, "status", "progress", "bytesDone"))
	total, totalOK := nativeObservationUint(value(transfer, "status", "progress", "totalBytes"))
	spec, err := seedSpecDigest(repo)
	receipt := rustFSBackupReceipt{
		Transfer: benchmarkIdentity(transfer), Parent: benchmarkIdentity(parent), Repository: benchmarkIdentity(repo),
		RepositorySpec: spec, Snapshot: text(transfer, "status", "snapshotID"), Bytes: done,
	}
	if err != nil || !doneOK || !totalOK || done != total || !receipt.valid() {
		return zero, errRustFSBackup
	}
	return receipt, nil
}

func rustFSReadyBackupRepository(repo object) bool {
	labels := valueObject(repo, "metadata", "labels")
	return text(labels, "velero.io/volume-namespace") == rustFSNamespace &&
		text(labels, "velero.io/storage-location") == "default" && text(labels, "velero.io/repository-type") == "kopia" &&
		text(repo, "spec", "volumeNamespace") == rustFSNamespace && text(repo, "spec", "backupStorageLocation") == "default" &&
		text(repo, "spec", "repositoryType") == "kopia" && text(repo, "spec", "resticIdentifier") == "" &&
		text(repo, "status", "phase") == "Ready"
}
