package main

func verifyOpenBaoAuditRestoreTransfer(restore object, pod, claim benchmarkResource, source openBaoAuditSnapshot, transfers []object) error {
	parent := benchmarkIdentity(restore)
	if !recoveredNativeObject(restore, "velero.io/v1", "Restore", "velero") ||
		pod.Namespace != parent.Name || !stageResourceMatches(pod, source.Pod.Name, parent.Name) ||
		!stageResourceMatches(claim, openBaoAuditRestoreClaim, pod.Namespace) || source.Pod.Namespace != openBaoNamespace ||
		!openBaoAuditSnapshotID.MatchString(source.Snapshot) {
		return errOpenBaoAuditArchive
	}
	selected := false
	for _, transfer := range transfers {
		labels, spec := valueObject(transfer, "metadata", "labels"), valueObject(transfer, "spec")
		if text(labels, "velero.io/restore-name") != parent.Name && text(labels, "velero.io/restore-uid") != parent.UID &&
			text(spec, "pod", "uid") != pod.UID && !controlledBy(transfer, restore) {
			continue
		}
		if selected || !openBaoAuditRestoredPayload(transfer, restore, pod, claim, source) {
			return errOpenBaoAuditArchive
		}
		selected = true
	}
	if !selected {
		return errOpenBaoAuditArchive
	}
	return nil
}

func openBaoAuditRestoredPayload(transfer, restore object, pod, claim benchmarkResource, source openBaoAuditSnapshot) bool {
	return filesystemRestoredPayload(transfer, restore, pod, claim, filesystemRestorePayload{
		Namespace: openBaoNamespace, Volume: "audit", Location: "default",
		Snapshot: source.Snapshot, Bytes: source.Bytes, MaxBytes: 40 * recoveryGiB,
	})
}

type filesystemRestorePayload struct {
	Namespace, Volume, Location, Snapshot string
	Bytes, MaxBytes                       uint64
}

func uniqueFilesystemRestoreTransfer(restore object, pod, claim benchmarkResource, payload filesystemRestorePayload,
	transfers []object, refused error,
) (benchmarkResource, error) {
	var zero, selected benchmarkResource
	if !recoveredStorageInventory(transfers, "velero.io/v1", "PodVolumeRestore", "velero") {
		return zero, refused
	}
	parent := benchmarkIdentity(restore)
	for _, transfer := range transfers {
		labels, spec := valueObject(transfer, "metadata", "labels"), valueObject(transfer, "spec")
		if !controlledBy(transfer, restore) && text(labels, "velero.io/restore-name") != parent.Name &&
			text(labels, "velero.io/restore-uid") != parent.UID && text(spec, "pod", "uid") != pod.UID &&
			text(labels, "velero.io/pvc-uid") != claim.UID {
			continue
		}
		if selected != zero || !filesystemRestoredPayload(transfer, restore, pod, claim, payload) {
			return zero, refused
		}
		selected = benchmarkIdentity(transfer)
	}
	if selected == zero {
		return zero, refused
	}
	return selected, nil
}

func filesystemRestoredPayload(transfer, restore object, pod, claim benchmarkResource, source filesystemRestorePayload) bool {
	if !filesystemRestorePayloadMatches(transfer, restore, pod, claim, source) || cleanVeleroResult(transfer) != nil {
		return false
	}
	done, doneOK := nativeObservationUint(value(transfer, "status", "progress", "bytesDone"))
	total, totalOK := nativeObservationUint(value(transfer, "status", "progress", "totalBytes"))
	return doneOK && totalOK && done == total && done > 0 && done <= source.MaxBytes
}

func filesystemRestorePayloadMatches(transfer, restore object, pod, claim benchmarkResource, source filesystemRestorePayload) bool {
	parent := benchmarkIdentity(restore)
	owners, _ := value(transfer, "metadata", "ownerReferences").([]any)
	if !recoveredNativeObject(transfer, "velero.io/v1", "PodVolumeRestore", "velero") ||
		len(owners) != 1 || !controlledBy(transfer, restore) {
		return false
	}
	labels, spec := valueObject(transfer, "metadata", "labels"), valueObject(transfer, "spec")
	size, sizeOK := nativeObservationUint(value(spec, "snapshotSize"))
	return text(labels, "velero.io/restore-name") == parent.Name && text(labels, "velero.io/restore-uid") == parent.UID &&
		text(labels, "velero.io/pod-uid") == pod.UID && text(labels, "velero.io/pvc-uid") == claim.UID &&
		text(spec, "pod", "kind") == "Pod" && text(spec, "pod", "name") == pod.Name &&
		text(spec, "pod", "namespace") == pod.Namespace && text(spec, "pod", "uid") == pod.UID &&
		text(spec, "sourceNamespace") == source.Namespace && text(spec, "volume") == source.Volume &&
		text(spec, "backupStorageLocation") == source.Location && text(spec, "uploaderType") == "kopia" &&
		absentOrEmptyString(value(spec, "repoIdentifier")) && text(spec, "snapshotID") == source.Snapshot &&
		sizeOK && size == source.Bytes && size > 0 && size <= source.MaxBytes
}
