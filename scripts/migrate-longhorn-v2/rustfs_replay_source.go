package main

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"
)

var (
	errRustFSReplayScope = errors.New("RustFS archive does not identify a single restorable pod and transfer")
	rustFSArchivePodName = regexp.MustCompile(`^rustfs-([a-z0-9]{1,10})-[a-z0-9]{5}$`)
)

type rustFSReplayScope struct {
	Pod                   benchmarkResource
	Backup                rustFSBackupReceipt
	TemplateHash          string
	ExpandedClaimCapacity string `json:",omitempty"`
}

func (s rustFSReplayScope) capacityBytes() uint64 {
	switch s.ExpandedClaimCapacity {
	case "":
		return defaultFilesystemBackupBytes
	case rustFSExpandedSize, rustFSGrownSize:
		return providerVolumeBytes(s.ExpandedClaimCapacity)
	default:
		return 0
	}
}

func (s rustFSReplayScope) validBackup() bool {
	return s.Backup.validWithin(s.capacityBytes())
}

func (s rustFSReplayScope) scratchGiB() uint64 {
	return (s.Backup.Bytes+recoveryGiB-1)/recoveryGiB + 2
}

func (c client) rustFSReadReplayScope(ctx context.Context, pod, claim benchmarkResource, expected rustFSBackupReceipt, size string, now time.Time) (rustFSReplayScope, error) {
	var zero rustFSReplayScope
	if !rustFSArchivePodName.MatchString(pod.Name) || !stageResourceMatches(pod, pod.Name, rustFSNamespace) ||
		(claim.Name != rustFSClaim && claim.Name != rustFSTarget) || !stageResourceMatches(claim, claim.Name, rustFSNamespace) {
		return zero, errRustFSReplayScope
	}
	scope := rustFSReplayScope{Pod: pod}
	if size != rustFSSize {
		if claim.Name != rustFSTarget || !rustFSReviewedExpansion(size) {
			return zero, errRustFSReplayScope
		}
		scope.ExpandedClaimCapacity = size
	}
	backup, err := c.rustFSSelectArchive(ctx, claim, pod, expected, scope.capacityBytes(), now)
	if err != nil {
		return zero, err
	}
	scope.Backup = backup
	parent, err := c.get(ctx, "backups.velero.io", "velero", backup.Parent.Name, false)
	if err != nil {
		return zero, err
	}
	transfers, err := c.list(ctx, "podvolumebackups.velero.io", "velero")
	if err != nil {
		return zero, err
	}
	return rustFSReplayScopeForTransfer(scope, claim, parent, transfers)
}

// rustFSReplayScopeForTransfer narrows an already qualified backup to a single
// archived RustFS pod. Transfers under other backups cannot affect this scope.
func rustFSReplayScopeForTransfer(scope rustFSReplayScope, claim benchmarkResource, parent object, transfers []object) (rustFSReplayScope, error) {
	var zero rustFSReplayScope
	pod, backup := scope.Pod, scope.Backup
	name := rustFSArchivePodName.FindStringSubmatch(pod.Name)
	phase := text(parent, "status", "phase")
	if len(name) != 2 || !stageResourceMatches(pod, pod.Name, rustFSNamespace) ||
		!kubeName.MatchString(claim.Name) || !stageResourceMatches(claim, claim.Name, rustFSNamespace) || !scope.validBackup() ||
		(scope.ExpandedClaimCapacity != "" && claim.Name != rustFSTarget) ||
		!recoveredNativeObject(parent, "velero.io/v1", "Backup", "velero") || benchmarkIdentity(parent) != backup.Parent ||
		(phase != "Completed" && phase != "PartiallyFailed") ||
		!recoveredStorageInventory(transfers, "velero.io/v1", "PodVolumeBackup", "velero") {
		return zero, errRustFSReplayScope
	}

	prefix := rustFSWorkload + "-" + name[1] + "-"
	matches := 0
	for _, transfer := range transfers {
		labels := valueObject(transfer, "metadata", "labels")
		owned := controlledBy(transfer, parent)
		if !owned && text(labels, "velero.io/backup-name") != backup.Parent.Name &&
			text(labels, "velero.io/backup-uid") != backup.Parent.UID && benchmarkIdentity(transfer) != backup.Transfer {
			continue
		}
		archived := valueObject(transfer, "spec", "pod")
		if text(archived, "uid") != pod.UID && text(labels, "velero.io/pvc-uid") != claim.UID &&
			(text(archived, "namespace") != rustFSNamespace || !strings.HasPrefix(text(archived, "name"), prefix)) &&
			benchmarkIdentity(transfer) != backup.Transfer {
			continue
		}
		matches++
		owners, _ := value(transfer, "metadata", "ownerReferences").([]any)
		if !owned || len(owners) != 1 || !rustFSReplayTransferMatches(transfer, pod, claim, backup) {
			return zero, errRustFSReplayScope
		}
	}
	if matches != 1 {
		return zero, errRustFSReplayScope
	}
	scope.TemplateHash = name[1]
	return scope, nil
}

func rustFSArchivePodMatches(transfer object, pod benchmarkResource) bool {
	archived := valueObject(transfer, "spec", "pod")
	return text(archived, "name") == pod.Name && text(archived, "namespace") == pod.Namespace &&
		text(archived, "uid") == pod.UID && text(archived, "kind") == "Pod"
}

func rustFSReplayTransferMatches(transfer object, pod, claim benchmarkResource, backup rustFSBackupReceipt) bool {
	labels := valueObject(transfer, "metadata", "labels")
	done, doneOK := nativeObservationUint(value(transfer, "status", "progress", "bytesDone"))
	total, totalOK := nativeObservationUint(value(transfer, "status", "progress", "totalBytes"))
	return benchmarkIdentity(transfer) == backup.Transfer &&
		text(labels, "velero.io/backup-name") == backup.Parent.Name && text(labels, "velero.io/backup-uid") == backup.Parent.UID &&
		text(labels, "velero.io/pvc-uid") == claim.UID && text(transfer, "metadata", "annotations", "velero.io/pvc-name") == claim.Name &&
		rustFSArchivePodMatches(transfer, pod) &&
		text(transfer, "spec", "volume") == "data" && text(transfer, "spec", "backupStorageLocation") == backup.Location.Name &&
		text(transfer, "spec", "uploaderType") == "kopia" && text(transfer, "spec", "repoIdentifier") == "" &&
		cleanVeleroResult(transfer) == nil &&
		text(transfer, "status", "snapshotID") == backup.Snapshot && doneOK && totalOK && done == backup.Bytes && total == backup.Bytes
}
