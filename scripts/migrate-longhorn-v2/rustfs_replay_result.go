package main

// rustFSReplayTransfer binds the clean restore result to the archived Kopia
// snapshot and the new Pod and claim UIDs. It excludes any other transfer
// from the one-Pod recovery, including a child with contradictory ownership.
func rustFSReplayTransfer(restore object, pod, claim benchmarkResource, scope rustFSReplayScope, transfers []object) (benchmarkResource, error) {
	var zero benchmarkResource
	parent := benchmarkIdentity(restore)
	if !recoveredNativeObject(restore, "velero.io/v1", "Restore", "velero") || cleanVeleroResult(restore) != nil ||
		!stageResourceMatches(pod, scope.Pod.Name, parent.Name) || !stageResourceMatches(claim, rustFSReplayClaim, parent.Name) ||
		scope.Pod.Namespace != rustFSNamespace || !scope.validBackup() ||
		!recoveredStorageInventory(transfers, "velero.io/v1", "PodVolumeRestore", "velero") {
		return zero, errRustFSReplayScope
	}
	var selected benchmarkResource
	for _, transfer := range transfers {
		labels, spec := valueObject(transfer, "metadata", "labels"), valueObject(transfer, "spec")
		owned := controlledBy(transfer, restore)
		if !owned && text(labels, "velero.io/restore-name") != parent.Name && text(labels, "velero.io/restore-uid") != parent.UID &&
			text(spec, "pod", "uid") != pod.UID && text(labels, "velero.io/pvc-uid") != claim.UID {
			continue
		}
		owners, _ := value(transfer, "metadata", "ownerReferences").([]any)
		snapshotSize, sizeOK := nativeObservationUint(value(spec, "snapshotSize"))
		done, doneOK := nativeObservationUint(value(transfer, "status", "progress", "bytesDone"))
		total, totalOK := nativeObservationUint(value(transfer, "status", "progress", "totalBytes"))
		if selected != zero || !owned || len(owners) != 1 || cleanVeleroResult(transfer) != nil ||
			text(labels, "velero.io/restore-name") != parent.Name || text(labels, "velero.io/restore-uid") != parent.UID ||
			text(labels, "velero.io/pod-uid") != pod.UID || text(labels, "velero.io/pvc-uid") != claim.UID ||
			!rustFSArchivePodMatches(transfer, pod) || text(spec, "sourceNamespace") != rustFSNamespace ||
			text(spec, "volume") != "data" || text(spec, "backupStorageLocation") != scope.Backup.Location.Name ||
			text(spec, "uploaderType") != "kopia" || !absentOrEmptyString(value(spec, "repoIdentifier")) ||
			text(spec, "snapshotID") != scope.Backup.Snapshot || !sizeOK || snapshotSize != scope.Backup.Bytes ||
			!doneOK || !totalOK || done == 0 || done != total || done > scope.scratchGiB()*recoveryGiB {
			return zero, errRustFSReplayScope
		}
		selected = benchmarkIdentity(transfer)
	}
	if selected == zero {
		return zero, errRustFSReplayScope
	}
	return selected, nil
}
