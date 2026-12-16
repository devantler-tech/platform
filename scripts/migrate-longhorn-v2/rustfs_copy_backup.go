package main

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"
)

const defaultFilesystemBackupBytes = 10 << 30

var (
	errRustFSBackup = errors.New("RustFS retained source has no qualified recent offsite transfer")
	rustFSSnapshot  = regexp.MustCompile(`^[a-f0-9]{32,64}$`)
	rustFSBackupR2  = regexp.MustCompile(`^https://[a-f0-9]{32}\.r2\.cloudflarestorage\.com/?$`)
)

type rustFSBackupReceipt struct {
	Transfer, Parent, Repository, Location benchmarkResource
	RepositorySpec, LocationSpec, Snapshot string
	Bytes                                  uint64
}

func (b rustFSBackupReceipt) valid() bool {
	return b.validWithin(defaultFilesystemBackupBytes)
}

func (b rustFSBackupReceipt) validWithin(capacity uint64) bool {
	return stageResourceMatches(b.Transfer, b.Transfer.Name, "velero") &&
		stageResourceMatches(b.Parent, b.Parent.Name, "velero") &&
		stageResourceMatches(b.Repository, b.Repository.Name, "velero") && stageResourceMatches(b.Location, "default", "velero") &&
		retentionDigest.MatchString(b.RepositorySpec) && retentionDigest.MatchString(b.LocationSpec) && rustFSSnapshot.MatchString(b.Snapshot) &&
		b.Bytes > 0 && b.Bytes <= capacity
}

func (c client) rustFSSelectBackup(ctx context.Context, original benchmarkResource, expected rustFSBackupReceipt, now time.Time) (rustFSBackupReceipt, error) {
	if !stageResourceMatches(original, rustFSClaim, rustFSNamespace) {
		return rustFSBackupReceipt{}, errRustFSBackup
	}
	return c.rustFSSelectArchive(ctx, original, benchmarkResource{}, expected, defaultFilesystemBackupBytes, now)
}

func (c client) rustFSSelectArchive(ctx context.Context, claim, pod benchmarkResource, expected rustFSBackupReceipt, capacity uint64, now time.Time) (rustFSBackupReceipt, error) {
	var zero rustFSBackupReceipt
	location, locationSpec, err := c.readRustFSBackupLocation(ctx, now)
	if err != nil || (expected != zero && (expected.Location != location || expected.LocationSpec != locationSpec)) {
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
	if !rustFSReadyBackupRepository(repository) {
		return zero, errRustFSBackup
	}
	transfers, err := c.list(ctx, "podvolumebackups.velero.io", "velero")
	if err != nil {
		return zero, errRustFSBackup
	}
	var selected rustFSBackupReceipt
	var latest time.Time
	tiedLatest := false
	for _, transfer := range transfers {
		if text(transfer, "metadata", "labels", "velero.io/pvc-uid") != claim.UID ||
			text(transfer, "status", "phase") != "Completed" ||
			text(transfer, "spec", "backupStorageLocation") != "default" || text(transfer, "spec", "uploaderType") != "kopia" ||
			(pod != (benchmarkResource{}) && !rustFSArchivePodMatches(transfer, pod)) ||
			(expected != zero && benchmarkIdentity(transfer) != expected.Transfer) {
			continue
		}
		completed, parseErr := time.Parse(time.RFC3339, text(transfer, "status", "completionTimestamp"))
		parentName := text(transfer, "metadata", "labels", "velero.io/backup-name")
		if parseErr != nil || completed.After(now) || now.Sub(completed) > 48*time.Hour || completed.Before(latest) || !kubeName.MatchString(parentName) {
			continue
		}
		parent, readErr := c.get(ctx, "backups.velero.io", "velero", parentName, true)
		if readErr != nil {
			return zero, errRustFSBackup
		}
		candidate, qualifyErr := rustFSQualifyBackup(claim, transfer, parent, repository, location, locationSpec, capacity, now)
		if qualifyErr != nil {
			continue
		}
		if completed.After(latest) {
			selected, latest = candidate, completed
			tiedLatest = false
		} else {
			tiedLatest = true
		}
	}
	if selected == zero || tiedLatest || (expected != zero && selected != expected) {
		return zero, errRustFSBackup
	}
	after, afterSpec, err := c.readRustFSBackupLocation(ctx, time.Now())
	if err != nil || after != location || afterSpec != locationSpec {
		return zero, errRustFSBackup
	}
	return selected, nil
}

func (c client) readRustFSBackupLocation(ctx context.Context, now time.Time) (benchmarkResource, string, error) {
	location, err := c.get(ctx, "backupstoragelocations.velero.io", "velero", "default", false)
	if err != nil || !rustFSBackupR2.MatchString(text(location, "spec", "config", "s3Url")) {
		return benchmarkResource{}, "", errRustFSBackup
	}
	return verifySeedBackupLocation(location, now)
}

func rustFSQualifyBackup(original benchmarkResource, transfer, parent, repo object, location benchmarkResource,
	locationSpec string, capacity uint64, now time.Time) (rustFSBackupReceipt, error) {
	if (original.Name != rustFSClaim && original.Name != rustFSTarget) || !stageResourceMatches(original, original.Name, rustFSNamespace) {
		return rustFSBackupReceipt{}, errRustFSBackup
	}
	return qualifyFilesystemBackup(original, rustFSWorkload, transfer, parent, repo, location, locationSpec, capacity, now)
}

func qualifyFilesystemBackup(original benchmarkResource, workload string, transfer, parent, repo object, location benchmarkResource,
	locationSpec string, capacity uint64, now time.Time) (rustFSBackupReceipt, error) {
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
	if !stageResourceMatches(original, original.Name, original.Namespace) || !kubeName.MatchString(original.Name) ||
		!kubeName.MatchString(original.Namespace) || !kubeName.MatchString(workload) || len(owners) != 1 || !controlledBy(transfer, parent) ||
		text(labels, "velero.io/pvc-uid") != original.UID ||
		text(transfer, "metadata", "annotations", "velero.io/pvc-name") != original.Name ||
		text(labels, "velero.io/backup-uid") != text(parent, "metadata", "uid") ||
		text(labels, "velero.io/backup-name") != text(parent, "metadata", "name") ||
		text(pod, "kind") != "Pod" || text(pod, "namespace") != original.Namespace ||
		!isolationUID.MatchString(text(pod, "uid")) || !kubeName.MatchString(text(pod, "name")) ||
		!strings.HasPrefix(text(pod, "name"), workload+"-") ||
		text(transfer, "spec", "volume") != "data" || text(transfer, "spec", "backupStorageLocation") != "default" ||
		text(transfer, "spec", "uploaderType") != "kopia" || text(transfer, "spec", "repoIdentifier") != "" ||
		text(parent, "spec", "storageLocation") != "default" || (phase != "Completed" && phase != "PartiallyFailed") ||
		cleanVeleroResult(transfer) != nil || !readyFilesystemBackupRepository(repo, original.Namespace) {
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
		Location: location, LocationSpec: locationSpec,
		RepositorySpec: spec, Snapshot: text(transfer, "status", "snapshotID"), Bytes: done,
	}
	if err != nil || !doneOK || !totalOK || done != total || !receipt.validWithin(capacity) {
		return zero, errRustFSBackup
	}
	return receipt, nil
}

func rustFSReadyBackupRepository(repo object) bool {
	return readyFilesystemBackupRepository(repo, rustFSNamespace)
}

func readyFilesystemBackupRepository(repo object, namespace string) bool {
	labels := valueObject(repo, "metadata", "labels")
	return text(labels, "velero.io/volume-namespace") == namespace &&
		text(labels, "velero.io/storage-location") == "default" && text(labels, "velero.io/repository-type") == "kopia" &&
		text(repo, "spec", "volumeNamespace") == namespace && text(repo, "spec", "backupStorageLocation") == "default" &&
		text(repo, "spec", "repositoryType") == "kopia" && text(repo, "spec", "resticIdentifier") == "" &&
		text(repo, "status", "phase") == "Ready"
}
