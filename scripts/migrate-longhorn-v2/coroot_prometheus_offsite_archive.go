package main

import (
	"context"
	"errors"
	"strings"
	"time"
)

var errCorootPrometheusOffsiteArchive = errors.New("the Prometheus claim has no single qualified recent offsite recovery source")

// Query samples old enough to have left Prometheus's active two-hour blocks
// before the filesystem backup began.
const corootPrometheusOffsiteSampleLag = 4 * time.Hour

type corootPrometheusOffsiteArchive struct {
	Claim, Pod         benchmarkResource
	Backup             rustFSBackupReceipt
	Started, Completed time.Time
	History            corootPrometheusHistory
}

func (c client) selectCorootPrometheusOffsiteArchive(ctx context.Context, native corootPrometheusSource,
	now time.Time,
) (corootPrometheusOffsiteArchive, error) {
	var zero corootPrometheusOffsiteArchive
	claim := benchmarkResource{Name: native.Volume.Claim, UID: native.Volume.ClaimUID, Namespace: native.Volume.Namespace}
	if !stageResourceMatches(claim, corootPrometheusClaim, corootPrometheusNamespace) ||
		!stageResourceMatches(native.Pod, native.Pod.Name, corootPrometheusNamespace) || !prometheusServingName(native.Pod.Name) {
		return zero, errCorootPrometheusOffsiteArchive
	}
	location, locationSpec, err := c.readRustFSBackupLocation(ctx, now)
	if err != nil {
		return zero, err
	}
	repositories, err := c.list(ctx, "backuprepositories.velero.io", "velero")
	if err != nil || !recoveredStorageInventory(repositories, "velero.io/v1", "BackupRepository", "velero") {
		return zero, errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	var repo object
	for _, current := range repositories {
		if text(current, "spec", "volumeNamespace") != corootPrometheusNamespace ||
			text(current, "spec", "backupStorageLocation") != "default" || text(current, "spec", "repositoryType") != "kopia" {
			continue
		}
		if repo != nil || !readyFilesystemBackupRepository(current, corootPrometheusNamespace) {
			return zero, errCorootPrometheusOffsiteArchive
		}
		repo = current
	}
	if repo == nil {
		return zero, errCorootPrometheusOffsiteArchive
	}
	transfers, err := c.list(ctx, "podvolumebackups.velero.io", "velero")
	if err != nil || !recoveredStorageInventory(transfers, "velero.io/v1", "PodVolumeBackup", "velero") {
		return zero, errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	var chosen corootPrometheusOffsiteArchive
	tied := false
	for _, transfer := range transfers {
		if !prometheusBackupChildMatches(transfer, claim, native.Pod) || text(transfer, "status", "phase") != "Completed" {
			continue
		}
		start, startErr := time.Parse(time.RFC3339, text(transfer, "status", "startTimestamp"))
		end, endErr := time.Parse(time.RFC3339, text(transfer, "status", "completionTimestamp"))
		name := text(transfer, "metadata", "labels", "velero.io/backup-name")
		if startErr != nil || endErr != nil || !end.After(now.Add(-48*time.Hour)) || end.Before(chosen.Completed) ||
			end.After(now) || !kubeName.MatchString(name) {
			continue
		}
		parent, err := c.get(ctx, "backups.velero.io", "velero", name, false)
		if err != nil {
			return zero, err
		}
		backup, err := qualifyFilesystemBackup(claim, corootPrometheusDeployment, transfer, parent, repo, location, locationSpec, defaultFilesystemBackupBytes, now)
		if err != nil {
			continue
		}
		if end.Equal(chosen.Completed) {
			tied = true
			continue
		}
		chosen = corootPrometheusOffsiteArchive{Claim: claim, Pod: native.Pod, Backup: backup, Started: start, Completed: end}
		tied = false
	}
	if chosen == zero || tied || !uniquePrometheusBackupChild(transfers, chosen) {
		return zero, errCorootPrometheusOffsiteArchive
	}
	history, err := readCorootPrometheusHistory(ctx, chosen.Pod, chosen.Started.Add(-corootPrometheusOffsiteSampleLag).Unix())
	if err != nil {
		return zero, err
	}
	after, err := readCorootPrometheusSource(ctx, c)
	if err != nil || after != native {
		return zero, errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	currentLocation, currentSpec, err := c.readRustFSBackupLocation(ctx, time.Now())
	if err != nil || currentLocation != location || currentSpec != locationSpec {
		return zero, errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	parent, parentErr := c.get(ctx, "backups.velero.io", "velero", chosen.Backup.Parent.Name, false)
	repository, repoErr := c.get(ctx, "backuprepositories.velero.io", "velero", chosen.Backup.Repository.Name, false)
	children, transfersErr := c.list(ctx, "podvolumebackups.velero.io", "velero")
	if err := errors.Join(parentErr, repoErr, transfersErr); err != nil {
		return zero, err
	}
	if !recoveredStorageInventory(children, "velero.io/v1", "PodVolumeBackup", "velero") ||
		!uniquePrometheusBackupChild(children, chosen) {
		return zero, errCorootPrometheusOffsiteArchive
	}
	transfer := uniqueOpenBaoObject(children, chosen.Backup.Transfer.Name)
	rebound, err := qualifyFilesystemBackup(claim, corootPrometheusDeployment, transfer, parent, repository, location, locationSpec, defaultFilesystemBackupBytes, time.Now())
	started, startErr := time.Parse(time.RFC3339, text(transfer, "status", "startTimestamp"))
	completed, completeErr := time.Parse(time.RFC3339, text(transfer, "status", "completionTimestamp"))
	if err != nil || startErr != nil || completeErr != nil || rebound != chosen.Backup ||
		!started.Equal(chosen.Started) || !completed.Equal(chosen.Completed) {
		return zero, errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	chosen.History = history
	return chosen, nil
}

func prometheusBackupChildMatches(transfer object, claim, pod benchmarkResource) bool {
	ref := valueObject(transfer, "spec", "pod")
	return text(ref, "kind") == "Pod" && text(ref, "name") == pod.Name && text(ref, "namespace") == pod.Namespace &&
		text(ref, "uid") == pod.UID && text(transfer, "spec", "volume") == "data" &&
		text(transfer, "metadata", "labels", "velero.io/pvc-uid") == claim.UID &&
		text(transfer, "metadata", "annotations", "velero.io/pvc-name") == claim.Name
}

func uniquePrometheusBackupChild(transfers []object, chosen corootPrometheusOffsiteArchive) bool {
	parts := corootPrometheusArchivedPod.FindStringSubmatch(chosen.Pod.Name)
	if len(parts) != 2 {
		return false
	}
	replicaPrefix := corootPrometheusDeployment + "-" + parts[1] + "-"
	matches := 0
	for _, obj := range transfers {
		labels := valueObject(obj, "metadata", "labels")
		exact := benchmarkIdentity(obj) == chosen.Backup.Transfer
		if text(labels, "velero.io/backup-uid") != chosen.Backup.Parent.UID &&
			text(labels, "velero.io/backup-name") != chosen.Backup.Parent.Name && !exact {
			continue
		}
		pod := valueObject(obj, "spec", "pod")
		sameSelector := text(pod, "namespace") == corootPrometheusNamespace && strings.HasPrefix(text(pod, "name"), replicaPrefix)
		if text(labels, "velero.io/pvc-uid") != chosen.Claim.UID && text(pod, "uid") != chosen.Pod.UID && !sameSelector && !exact {
			continue
		}
		if !exact || !prometheusBackupChildMatches(obj, chosen.Claim, chosen.Pod) {
			return false
		}
		matches++
	}
	return matches == 1
}
