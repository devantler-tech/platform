package main

import (
	"errors"
	"regexp"
	"strings"
)

const (
	laneStoreNamespace = "agentic-engineer"
	laneStoreName      = "lane-store"
	laneStoreV1Class   = "longhorn-wffc"
	laneStoreSize      = "2Gi"
)

var errLaneStoreBackup = errors.New("the lane-store backup or its source is unverified")
var laneStoreSnapshotID = regexp.MustCompile(`^[a-f0-9]{32}$`)

func laneStoreCompletedSnapshot(backup, claim, pod object, transfers []object) (string, error) {
	if text(backup, "apiVersion") != "velero.io/v1" || text(backup, "kind") != "Backup" ||
		!seedVeleroIdentity(backup) || text(backup, "spec", "storageLocation") != "default" || cleanVeleroResult(backup) != nil ||
		!stageResourceMatches(benchmarkIdentity(claim), laneStoreName, laneStoreNamespace) ||
		!strings.HasPrefix(text(pod, "metadata", "name"), laneStoreName+"-") ||
		!stageResourceMatches(benchmarkIdentity(pod), text(pod, "metadata", "name"), laneStoreNamespace) {
		return "", errLaneStoreBackup
	}
	var snapshot string
	for _, transfer := range transfers {
		tags := valueObject(transfer, "spec", "tags")
		if !controlledBy(transfer, backup) && text(tags, "backup-uid") != text(backup, "metadata", "uid") &&
			text(tags, "backup") != text(backup, "metadata", "name") {
			continue
		}
		if snapshot != "" || !laneStoreBackupTransferMatches(transfer, backup, claim, pod) {
			return "", errLaneStoreBackup
		}
		snapshot = text(transfer, "status", "snapshotID")
	}
	if snapshot == "" {
		return "", errLaneStoreBackup
	}
	return snapshot, nil
}

func laneStoreBackupTransferMatches(transfer, backup, claim, pod object) bool {
	spec := valueObject(transfer, "spec")
	tags := valueObject(spec, "tags")
	status := valueObject(transfer, "status")
	done, doneOK := nativeObservationUint(value(status, "progress", "bytesDone"))
	total, totalOK := nativeObservationUint(value(status, "progress", "totalBytes"))
	return text(transfer, "apiVersion") == "velero.io/v1" && text(transfer, "kind") == "PodVolumeBackup" &&
		seedVeleroIdentity(transfer) && controlledBy(transfer, backup) && cleanVeleroResult(transfer) == nil &&
		text(spec, "uploaderType") == "kopia" && text(spec, "backupStorageLocation") == "default" &&
		text(spec, "repoIdentifier") == "" && text(spec, "volume") == "data" &&
		text(spec, "pod", "kind") == "Pod" && text(spec, "pod", "namespace") == laneStoreNamespace &&
		text(spec, "pod", "name") == text(pod, "metadata", "name") && text(spec, "pod", "uid") == text(pod, "metadata", "uid") &&
		text(tags, "backup") == text(backup, "metadata", "name") && text(tags, "backup-uid") == text(backup, "metadata", "uid") &&
		text(tags, "ns") == laneStoreNamespace && text(tags, "pod") == text(spec, "pod", "name") &&
		text(tags, "pod-uid") == text(spec, "pod", "uid") && text(tags, "pvc-uid") == text(claim, "metadata", "uid") &&
		text(tags, "volume") == "data" && laneStoreSnapshotID.MatchString(text(status, "snapshotID")) &&
		doneOK && totalOK && done != 0 && done == total && done <= 2*recoveryGiB
}
