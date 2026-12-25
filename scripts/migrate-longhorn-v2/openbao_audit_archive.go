package main

import (
	"errors"
	"regexp"
	"time"
)

var errOpenBaoAuditArchive = errors.New("the OpenBao audit backup is not an exact replay candidate")
var openBaoAuditSnapshotID = regexp.MustCompile(`^[a-f0-9]{32}$`)

type openBaoAuditSnapshot struct {
	Backup, Transfer, Claim, Pod benchmarkResource
	Snapshot, ParentPhase        string
	Bytes                        uint64
	Completed, Expires           time.Time
}

// Select one exact audit payload. A partially failed parent can identify a
// candidate for isolated replay, but this binding alone permits no retirement.
func selectOpenBaoAuditSnapshot(claim benchmarkResource, member string, backup object, transfers []object, now time.Time) (openBaoAuditSnapshot, error) {
	var zero openBaoAuditSnapshot
	if !knownOpenBaoMember(member) || !stageResourceMatches(claim, "audit-"+member, "openbao") ||
		!recoveredNativeObject(backup, "velero.io/v1", "Backup", "velero") || text(backup, "spec", "storageLocation") != "default" {
		return zero, errOpenBaoAuditArchive
	}
	phase := text(backup, "status", "phase")
	if phase != "Completed" && phase != "PartiallyFailed" {
		return zero, errOpenBaoAuditArchive
	}
	started, startErr := time.Parse(time.RFC3339, text(backup, "status", "startTimestamp"))
	finished, finishErr := time.Parse(time.RFC3339, text(backup, "status", "completionTimestamp"))
	expires, expiresErr := time.Parse(time.RFC3339, text(backup, "status", "expiration"))
	if startErr != nil || finishErr != nil || expiresErr != nil || finished.Before(started) || finished.After(now) || !expires.After(now) {
		return zero, errOpenBaoAuditArchive
	}
	parent := benchmarkIdentity(backup)
	var result openBaoAuditSnapshot
	for _, transfer := range transfers {
		labels, tags := valueObject(transfer, "metadata", "labels"), valueObject(transfer, "spec", "tags")
		if text(labels, "velero.io/backup-uid") != parent.UID && text(tags, "backup-uid") != parent.UID && !controlledBy(transfer, backup) {
			continue
		}
		if text(labels, "velero.io/pvc-uid") != claim.UID && text(tags, "pvc-uid") != claim.UID &&
			(text(transfer, "spec", "pod", "name") != member || text(transfer, "spec", "volume") != "audit") {
			continue
		}
		current, err := bindOpenBaoAuditTransfer(claim, member, backup, transfer, started, finished)
		if err != nil || result.Snapshot != "" {
			return zero, errOpenBaoAuditArchive
		}
		result = current
	}
	if result.Snapshot == "" {
		return zero, errOpenBaoAuditArchive
	}
	result.ParentPhase, result.Expires = phase, expires
	return result, nil
}

func bindOpenBaoAuditTransfer(claim benchmarkResource, member string, backup, transfer object, earliest, latest time.Time) (openBaoAuditSnapshot, error) {
	var zero openBaoAuditSnapshot
	parent := benchmarkIdentity(backup)
	owners, _ := value(transfer, "metadata", "ownerReferences").([]any)
	if !recoveredNativeObject(transfer, "velero.io/v1", "PodVolumeBackup", "velero") || len(owners) != 1 ||
		!controlledBy(transfer, backup) || cleanVeleroResult(transfer) != nil {
		return zero, errOpenBaoAuditArchive
	}
	spec, labels := valueObject(transfer, "spec"), valueObject(transfer, "metadata", "labels")
	tags, status := valueObject(spec, "tags"), valueObject(transfer, "status")
	pod := benchmarkResource{Name: text(spec, "pod", "name"), Namespace: text(spec, "pod", "namespace"), UID: text(spec, "pod", "uid")}
	if text(spec, "pod", "kind") != "Pod" || !stageResourceMatches(pod, member, claim.Namespace) ||
		text(spec, "volume") != "audit" || text(spec, "uploaderType") != "kopia" || text(spec, "backupStorageLocation") != "default" ||
		!absentOrEmptyString(value(spec, "repoIdentifier")) || text(labels, "velero.io/pvc-uid") != claim.UID ||
		text(labels, "velero.io/backup-name") != parent.Name || text(labels, "velero.io/backup-uid") != parent.UID ||
		text(tags, "backup") != parent.Name || text(tags, "backup-uid") != parent.UID || text(tags, "ns") != claim.Namespace ||
		text(tags, "pod") != member || text(tags, "pod-uid") != pod.UID || text(tags, "pvc-uid") != claim.UID || text(tags, "volume") != "audit" {
		return zero, errOpenBaoAuditArchive
	}
	snapshot := text(status, "snapshotID")
	finished, err := time.Parse(time.RFC3339, text(status, "completionTimestamp"))
	total, totalOK := nativeObservationUint(value(status, "progress", "totalBytes"))
	done, doneOK := nativeObservationUint(value(status, "progress", "bytesDone"))
	if err != nil || finished.Before(earliest) || finished.After(latest) || !openBaoAuditSnapshotID.MatchString(snapshot) ||
		!totalOK || !doneOK || total == 0 || total != done || total > 40*recoveryGiB {
		return zero, errOpenBaoAuditArchive
	}
	return openBaoAuditSnapshot{Backup: parent, Transfer: benchmarkIdentity(transfer), Claim: claim, Pod: pod,
		Snapshot: snapshot, Bytes: total, Completed: finished}, nil
}
