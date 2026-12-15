package main

import (
	"context"
	"errors"
	"strings"
	"time"
)

var errKubescapeReplaySource = errors.New("the exact serving Kubescape PVC and recent offsite archive are unverified")

type kubescapeServingStorage struct {
	Claim, PV, Volume, Pod benchmarkResource
}

type kubescapeQualifiedArchive struct {
	Storage                    kubescapeServingStorage
	Source                     kubescapeReplaySource
	Starts, Completes, Expires time.Time
}

// readKubescapeQualifiedArchive only reads native API state. It identifies the
// current archive; the independent before-and-after scan witness is a separate
// requirement before it may be restored.
func (c client) readKubescapeQualifiedArchive(ctx context.Context, now time.Time) (kubescapeQualifiedArchive, error) {
	var zero kubescapeQualifiedArchive
	serving, err := c.readKubescapeServingStorage(ctx)
	if err != nil {
		return zero, err
	}
	location, locationSpec, err := c.readRustFSBackupLocation(ctx, now)
	if err != nil {
		return zero, errKubescapeReplaySource
	}

	repos, err := c.list(ctx, "backuprepositories.velero.io", "velero")
	if err != nil || !recoveredStorageInventory(repos, "velero.io/v1", "BackupRepository", "velero") {
		return zero, errKubescapeReplaySource
	}
	var repo object
	for _, item := range repos {
		if text(item, "spec", "volumeNamespace") != kubescapeReplayNamespace ||
			text(item, "spec", "backupStorageLocation") != location.Name || text(item, "spec", "repositoryType") != "kopia" {
			continue
		}
		if repo != nil || !readyFilesystemBackupRepository(item, kubescapeReplayNamespace) {
			return zero, errKubescapeReplaySource
		}
		repo = item
	}

	parents, err := c.list(ctx, "backups.velero.io", "velero")
	if repo == nil || err != nil || !recoveredStorageInventory(parents, "velero.io/v1", "Backup", "velero") {
		return zero, errKubescapeReplaySource
	}
	transfers, err := c.list(ctx, "podvolumebackups.velero.io", "velero")
	if err != nil || !recoveredStorageInventory(transfers, "velero.io/v1", "PodVolumeBackup", "velero") {
		return zero, errKubescapeReplaySource
	}
	parent, transfer := latestKubescapeArchive(serving, parents, transfers, now)
	archive, err := qualifyKubescapeArchive(serving, parent, transfer, repo, location, locationSpec, now)
	if err != nil {
		return zero, err
	}
	current, err := c.readKubescapeServingStorage(ctx)
	if err != nil || current != serving {
		return zero, errKubescapeReplaySource
	}
	currentLocation, currentSpec, err := c.readRustFSBackupLocation(ctx, time.Now())
	if err != nil || currentLocation != location || currentSpec != locationSpec {
		return zero, errKubescapeReplaySource
	}
	return archive, nil
}

func qualifyKubescapeArchive(serving kubescapeServingStorage, parent, transfer, repo object,
	location benchmarkResource, locationSpec string, now time.Time,
) (kubescapeQualifiedArchive, error) {
	var zero kubescapeQualifiedArchive
	issues := value(parent, "status", "errors")
	if text(parent, "status", "phase") != "Completed" || (issues != nil && issues != float64(0)) ||
		!rustFSArchivePodMatches(transfer, serving.Pod) || text(transfer, "spec", "tags", "pvc-uid") != serving.Claim.UID {
		return zero, errKubescapeReplaySource
	}
	verified, err := qualifyFilesystemBackup(serving.Claim, "storage", transfer, parent, repo, location, locationSpec,
		defaultFilesystemBackupBytes, now)
	if err != nil {
		return zero, errKubescapeReplaySource
	}
	schedule := text(parent, "metadata", "labels", "velero.io/schedule-name")
	if schedule != "" && (len(schedule) > 63 || !kubeName.MatchString(schedule)) {
		return zero, errKubescapeReplaySource
	}
	// The native qualifier parsed and bounded each of these clock values.
	start, _ := time.Parse(time.RFC3339, text(parent, "status", "startTimestamp"))
	completion, _ := time.Parse(time.RFC3339, text(parent, "status", "completionTimestamp"))
	expiry, _ := time.Parse(time.RFC3339, text(parent, "status", "expiration"))
	return kubescapeQualifiedArchive{
		Storage: serving, Source: kubescapeReplaySource{Pod: serving.Pod, Claim: serving.Claim, Backup: verified, BackupSchedule: schedule},
		Starts: start, Completes: completion, Expires: expiry,
	}, nil
}

// Verify the archive selected by the request. A newer scheduled backup does
// not change the snapshot associated with a restore that already started.
func (c client) verifyKubescapeReplayArchive(ctx context.Context, expected kubescapeQualifiedArchive) error {
	serving, err := c.readKubescapeServingStorage(ctx)
	if err != nil || serving != expected.Storage {
		return errKubescapeReplaySource
	}
	now := time.Now().UTC()
	location, locationSpec, err := c.readRustFSBackupLocation(ctx, now)
	if err != nil {
		return errKubescapeReplaySource
	}
	backup := expected.Source.Backup
	parent, err := c.get(ctx, "backups.velero.io", "velero", backup.Parent.Name, false)
	if err != nil {
		return errKubescapeReplaySource
	}
	transfer, err := c.get(ctx, "podvolumebackups.velero.io", "velero", backup.Transfer.Name, false)
	if err != nil {
		return errKubescapeReplaySource
	}
	repo, err := c.get(ctx, "backuprepositories.velero.io", "velero", backup.Repository.Name, false)
	if err != nil {
		return errKubescapeReplaySource
	}
	archive, err := qualifyKubescapeArchive(serving, parent, transfer, repo, location, locationSpec, now)
	if err != nil || archive != expected {
		return errKubescapeReplaySource
	}
	after, afterSpec, err := c.readRustFSBackupLocation(ctx, time.Now().UTC())
	if err != nil || after != location || afterSpec != locationSpec {
		return errKubescapeReplaySource
	}
	current, err := c.readKubescapeServingStorage(ctx)
	if err != nil || current != serving {
		return errKubescapeReplaySource
	}
	return nil
}

// Retirement can outlive Velero's retention window once an outcome is
// durable. The fallback identifies the live serving storage by UID; it
// establishes no archive proof and cannot authorize a new Restore.
func (r kubescapeReplayRecord) verifyKubescapeRetirementSource(ctx context.Context, c client) error {
	if (r.Result == nil && r.Failure == nil) || r.Archive.Expires.IsZero() || time.Now().Before(r.Archive.Expires) {
		return c.verifyKubescapeReplayArchive(ctx, r.Archive)
	}
	current, err := c.readKubescapeServingStorage(ctx)
	expected := r.Archive.Storage
	if err != nil || current.Claim != expected.Claim || current.PV != expected.PV || current.Volume != expected.Volume {
		return errKubescapeReplaySource
	}
	return nil
}

// Prefer the most recent complete parent that attempted the scoped payload.
// An ambiguous or wrong newest transfer must not silently select an old backup.
func latestKubescapeArchive(serving kubescapeServingStorage, parents, transfers []object, now time.Time) (object, object) {
	var parent, transfer object
	var latest time.Time
	var tied bool
	for _, candidate := range parents {
		identity := benchmarkIdentity(candidate)
		starts, err := time.Parse(time.RFC3339, text(candidate, "status", "startTimestamp"))
		issues := value(candidate, "status", "errors")
		if text(candidate, "status", "phase") != "Completed" || text(candidate, "spec", "storageLocation") != "default" ||
			(issues != nil && issues != float64(0)) || err != nil || !starts.After(now.Add(-48*time.Hour)) ||
			starts.After(now) || starts.Before(latest) {
			continue
		}
		var matches []object
		for _, child := range transfers {
			labels := valueObject(child, "metadata", "labels")
			archived := valueObject(child, "spec", "pod")
			linked := controlledBy(child, candidate) || text(labels, "velero.io/backup-name") == identity.Name ||
				text(labels, "velero.io/backup-uid") == identity.UID
			scoped := text(labels, "velero.io/pvc-uid") == serving.Claim.UID || text(archived, "uid") == serving.Pod.UID ||
				(text(archived, "namespace") == kubescapeReplayNamespace && strings.HasPrefix(text(archived, "name"), "storage-"))
			if linked && scoped {
				matches = append(matches, child)
			}
		}
		if len(matches) == 0 {
			continue
		}
		if starts.Equal(latest) {
			tied = true
			continue
		}
		latest, parent, transfer, tied = starts, candidate, nil, false
		if len(matches) == 1 {
			transfer = matches[0]
		}
	}
	if tied {
		return nil, nil
	}
	return parent, transfer
}

func (c client) readKubescapeServingStorage(ctx context.Context) (kubescapeServingStorage, error) {
	var zero kubescapeServingStorage
	claim, err := c.get(ctx, "persistentvolumeclaims", kubescapeReplayNamespace, kubescapeServingClaim, false)
	if err != nil || !recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", kubescapeReplayNamespace) ||
		text(claim, "status", "phase") != "Bound" || text(claim, "spec", "storageClassName") != "longhorn-v2" ||
		text(claim, "spec", "volumeMode") != "Filesystem" ||
		providerVolumeBytes(text(claim, "status", "capacity", "storage")) != defaultFilesystemBackupBytes {
		return zero, errKubescapeReplaySource
	}
	claimID := benchmarkIdentity(claim)
	pv, err := c.get(ctx, "persistentvolumes", "", text(claim, "spec", "volumeName"), false)
	if err != nil || !recoveredNativeObject(pv, "v1", "PersistentVolume", "") ||
		text(pv, "status", "phase") != "Bound" || text(pv, "spec", "persistentVolumeReclaimPolicy") != "Retain" ||
		text(pv, "spec", "storageClassName") != "longhorn-v2" || text(pv, "spec", "csi", "driver") != "driver.longhorn.io" ||
		text(pv, "spec", "claimRef", "uid") != claimID.UID || text(pv, "spec", "claimRef", "name") != claimID.Name ||
		text(pv, "spec", "claimRef", "namespace") != claimID.Namespace || text(pv, "spec", "csi", "volumeHandle") != text(pv, "metadata", "name") {
		return zero, errKubescapeReplaySource
	}
	volume, err := c.get(ctx, "volumes.longhorn.io", "longhorn-system", text(pv, "metadata", "name"), false)
	if err != nil || !recoveredNativeObject(volume, "longhorn.io/v1beta2", "Volume", "longhorn-system") ||
		text(volume, "spec", "dataEngine") != "v2" || text(volume, "status", "state") != "attached" ||
		text(volume, "status", "robustness") != "healthy" {
		return zero, errKubescapeReplaySource
	}
	pods, err := c.list(ctx, "pods", kubescapeReplayNamespace)
	if err != nil || !recoveredStorageInventory(pods, "v1", "Pod", kubescapeReplayNamespace) {
		return zero, errKubescapeReplaySource
	}
	pod := kubescapeServingPod(pods)
	if pod == nil || text(pod, "spec", "nodeName") != text(volume, "status", "currentNodeID") {
		return zero, errKubescapeReplaySource
	}
	return kubescapeServingStorage{Claim: claimID, PV: benchmarkIdentity(pv), Volume: benchmarkIdentity(volume), Pod: benchmarkIdentity(pod)}, nil
}

func kubescapeServingPod(pods []object) object {
	var selected object
	for _, pod := range pods {
		phase := text(pod, "status", "phase")
		if phase == "Failed" || phase == "Succeeded" {
			continue
		}
		volumes, _ := value(pod, "spec", "volumes").([]any)
		for _, value := range volumes {
			volume, _ := value.(object)
			if text(volume, "persistentVolumeClaim", "claimName") != kubescapeServingClaim {
				continue
			}
			if selected != nil || phase != "Running" || text(volume, "name") != "data" ||
				!recoveredNativeObject(pod, "v1", "Pod", kubescapeReplayNamespace) ||
				!kubescapeArchivedPodName.MatchString(text(pod, "metadata", "name")) ||
				!ready(valueObject(pod, "status")) || text(pod, "spec", "nodeName") == "" || !kubescapeServingMount(pod) {
				return nil
			}
			selected = pod
		}
	}
	return selected
}

func kubescapeServingMount(pod object) bool {
	containers, _ := value(pod, "spec", "containers").([]any)
	for _, entry := range containers {
		container, _ := entry.(object)
		if text(container, "name") != "apiserver" {
			continue
		}
		mounts, _ := value(container, "volumeMounts").([]any)
		for _, entry := range mounts {
			mount, _ := entry.(object)
			if text(mount, "mountPath") == "/data" {
				return text(mount, "name") == "data" && text(mount, "subPath") == "" &&
					text(mount, "subPathExpr") == "" && value(mount, "readOnly") != true
			}
		}
	}
	return false
}
