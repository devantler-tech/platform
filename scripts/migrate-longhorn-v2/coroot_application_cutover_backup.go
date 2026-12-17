package main

import (
	"context"
	"errors"
	"time"
)

var errCorootApplicationBackup = errors.New("the selected Coroot application member has no qualified recent offsite backup")

type corootApplicationBackup struct {
	Transfer, Parent, Repository, Location benchmarkResource
	Claim, Pod                             benchmarkResource
	RepositorySpec, LocationSpec, Snapshot string
	Bytes                                  uint64
	Completed                              time.Time
}

func (b corootApplicationBackup) matches(member corootApplicationMember) bool {
	return b.Pod == member.Pod && b.Claim == corootApplicationProviderDisk(member.Source).Claim &&
		stageResourceMatches(b.Transfer, b.Transfer.Name, "velero") &&
		stageResourceMatches(b.Parent, b.Parent.Name, "velero") &&
		stageResourceMatches(b.Repository, b.Repository.Name, "velero") &&
		stageResourceMatches(b.Location, "default", "velero") &&
		retentionDigest.MatchString(b.RepositorySpec) && retentionDigest.MatchString(b.LocationSpec) &&
		rustFSSnapshot.MatchString(b.Snapshot) && b.Bytes > 0 && !b.Completed.IsZero()
}

func (c client) selectCorootApplicationBackup(ctx context.Context, member corootApplicationMember, now time.Time) (corootApplicationBackup, error) {
	var zero corootApplicationBackup
	location, spec, err := c.readRustFSBackupLocation(ctx, now)
	if err != nil {
		return zero, errors.Join(err, errCorootApplicationBackup)
	}
	repositories, err := c.list(ctx, "backuprepositories.velero.io", "velero")
	if err != nil || !recoveredStorageInventory(repositories, "velero.io/v1", "BackupRepository", "velero") {
		return zero, errors.Join(err, errCorootApplicationBackup)
	}
	var repo object
	for _, candidate := range repositories {
		if text(candidate, "spec", "volumeNamespace") != corootApplicationNamespace ||
			text(candidate, "spec", "backupStorageLocation") != "default" || text(candidate, "spec", "repositoryType") != "kopia" {
			continue
		}
		if repo != nil || text(candidate, "status", "phase") != "Ready" || value(candidate, "metadata", "deletionTimestamp") != nil {
			return zero, errCorootApplicationBackup
		}
		repo = candidate
	}
	if repo == nil {
		return zero, errCorootApplicationBackup
	}
	transfers, err := c.list(ctx, "podvolumebackups.velero.io", "velero")
	if err != nil || !recoveredStorageInventory(transfers, "velero.io/v1", "PodVolumeBackup", "velero") {
		return zero, errors.Join(err, errCorootApplicationBackup)
	}
	var selected corootApplicationBackup
	tied := false
	for _, transfer := range transfers {
		if text(transfer, "metadata", "labels", "velero.io/pvc-uid") != member.Source.ClaimUID ||
			text(transfer, "status", "phase") != "Completed" || text(transfer, "spec", "pod", "uid") != member.Pod.UID {
			continue
		}
		name := text(transfer, "metadata", "labels", "velero.io/backup-name")
		completed, err := time.Parse(time.RFC3339, text(transfer, "status", "completionTimestamp"))
		if err != nil || !kubeName.MatchString(name) || completed.Before(now.Add(-48*time.Hour)) || completed.Before(selected.Completed) {
			continue
		}
		parent, err := c.get(ctx, "backups.velero.io", "velero", name, true)
		if err != nil {
			return zero, err
		}
		candidate, err := qualifyCorootApplicationBackup(member, transfer, parent, repo, location, spec, now)
		if err != nil {
			continue
		}
		if candidate.Completed.Equal(selected.Completed) {
			tied = true
			continue
		}
		selected, tied = candidate, false
	}
	if selected == zero || tied {
		return zero, errCorootApplicationBackup
	}
	if after, afterSpec, err := c.readRustFSBackupLocation(ctx, time.Now()); err != nil || after != location || afterSpec != spec {
		return zero, errors.Join(err, errCorootApplicationBackup)
	}
	return selected, nil
}

func qualifyCorootApplicationBackup(member corootApplicationMember, transfer, parent, repo object,
	location benchmarkResource, locationSpec string, now time.Time) (corootApplicationBackup, error) {
	var zero corootApplicationBackup
	labels := valueObject(transfer, "metadata", "labels")
	parentID := benchmarkIdentity(parent)
	pod := valueObject(transfer, "spec", "pod")
	owners, _ := value(transfer, "metadata", "ownerReferences").([]any)
	if !recoveredNativeObject(parent, "velero.io/v1", "Backup", "velero") ||
		!recoveredNativeObject(transfer, "velero.io/v1", "PodVolumeBackup", "velero") ||
		!recoveredNativeObject(repo, "velero.io/v1", "BackupRepository", "velero") ||
		!stageResourceMatches(location, "default", "velero") || !retentionDigest.MatchString(locationSpec) ||
		!stageResourceMatches(member.Pod, member.Pod.Name, corootApplicationNamespace) ||
		member.Source.Namespace != corootApplicationNamespace || member.Source.Claim != "data-"+member.Pod.Name ||
		!isolationUID.MatchString(member.Source.ClaimUID) || len(owners) != 1 || !controlledBy(transfer, parent) ||
		text(labels, "velero.io/pvc-uid") != member.Source.ClaimUID ||
		text(transfer, "metadata", "annotations", "velero.io/pvc-name") != member.Source.Claim ||
		text(labels, "velero.io/backup-uid") != parentID.UID || text(labels, "velero.io/backup-name") != parentID.Name ||
		text(pod, "kind") != "Pod" || text(pod, "name") != member.Pod.Name ||
		text(pod, "namespace") != member.Pod.Namespace || text(pod, "uid") != member.Pod.UID ||
		text(transfer, "spec", "volume") != "data" || text(transfer, "spec", "backupStorageLocation") != "default" ||
		text(transfer, "spec", "uploaderType") != "kopia" || !absentOrEmptyString(value(transfer, "spec", "repoIdentifier")) ||
		text(repo, "spec", "volumeNamespace") != member.Pod.Namespace || text(repo, "spec", "backupStorageLocation") != "default" ||
		text(repo, "spec", "repositoryType") != "kopia" || text(repo, "status", "phase") != "Ready" ||
		text(parent, "spec", "storageLocation") != "default" || cleanVeleroResult(transfer) != nil {
		return zero, errCorootApplicationBackup
	}
	phase := text(parent, "status", "phase")
	started, startErr := time.Parse(time.RFC3339, text(transfer, "status", "startTimestamp"))
	completed, completeErr := time.Parse(time.RFC3339, text(transfer, "status", "completionTimestamp"))
	parentStart, parentStartErr := time.Parse(time.RFC3339, text(parent, "status", "startTimestamp"))
	parentEnd, parentEndErr := time.Parse(time.RFC3339, text(parent, "status", "completionTimestamp"))
	expires, expiryErr := time.Parse(time.RFC3339, text(parent, "status", "expiration"))
	if (phase != "Completed" && phase != "PartiallyFailed") || startErr != nil || completeErr != nil ||
		parentStartErr != nil || parentEndErr != nil || expiryErr != nil || started.Before(parentStart) || completed.Before(started) ||
		parentEnd.Before(completed) || parentEnd.After(now) || completed.Before(now.Add(-48*time.Hour)) || !expires.After(now.Add(time.Hour)) {
		return zero, errCorootApplicationBackup
	}
	done, doneOK := nativeObservationUint(value(transfer, "status", "progress", "bytesDone"))
	total, totalOK := nativeObservationUint(value(transfer, "status", "progress", "totalBytes"))
	snapshot := text(transfer, "status", "snapshotID")
	spec, err := seedSpecDigest(repo)
	if err != nil || !doneOK || !totalOK || done == 0 || done != total || !rustFSSnapshot.MatchString(snapshot) {
		return zero, errCorootApplicationBackup
	}
	return corootApplicationBackup{Transfer: benchmarkIdentity(transfer), Parent: parentID, Repository: benchmarkIdentity(repo),
		Claim: corootApplicationProviderDisk(member.Source).Claim, Pod: member.Pod, Location: location,
		RepositorySpec: spec, LocationSpec: locationSpec, Snapshot: snapshot, Bytes: done, Completed: completed}, nil
}
