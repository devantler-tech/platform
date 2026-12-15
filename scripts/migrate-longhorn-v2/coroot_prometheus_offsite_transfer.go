package main

import "strings"

func qualifyCorootPrometheusOffsiteTransfer(restore object, pod, claim benchmarkResource, source corootPrometheusOffsiteArchive,
	transfers []object,
) (benchmarkResource, error) {
	var zero benchmarkResource
	parent := benchmarkIdentity(restore)
	run, named := strings.CutPrefix(parent.Name, corootPrometheusReplayPrefix)
	if !named || !validCanonicalRunID(run) || !recoveredNativeObject(restore, "velero.io/v1", "Restore", "velero") ||
		cleanVeleroResult(restore) != nil || !stageResourceMatches(pod, source.Pod.Name, parent.Name) ||
		!stageResourceMatches(claim, corootPrometheusReplayClaim, parent.Name) || source.Pod.Namespace != corootPrometheusNamespace ||
		pod.UID == source.Pod.UID || claim.UID == source.Claim.UID || !source.Backup.valid() ||
		!recoveredStorageInventory(transfers, "velero.io/v1", "PodVolumeRestore", "velero") {
		return zero, errCorootPrometheusOffsiteArchive
	}
	payload := filesystemRestorePayload{Namespace: corootPrometheusNamespace, Volume: "data",
		Location: source.Backup.Location.Name, Snapshot: source.Backup.Snapshot, Bytes: source.Backup.Bytes, MaxBytes: 12 * recoveryGiB}
	var selected benchmarkResource
	for _, transfer := range transfers {
		labels, spec := valueObject(transfer, "metadata", "labels"), valueObject(transfer, "spec")
		if !controlledBy(transfer, restore) && text(labels, "velero.io/restore-name") != parent.Name &&
			text(labels, "velero.io/restore-uid") != parent.UID && text(spec, "pod", "uid") != pod.UID &&
			text(labels, "velero.io/pvc-uid") != claim.UID {
			continue
		}
		if selected != zero || !filesystemRestoredPayload(transfer, restore, pod, claim, payload) {
			return zero, errCorootPrometheusOffsiteArchive
		}
		selected = benchmarkIdentity(transfer)
	}
	if selected == zero {
		return zero, errCorootPrometheusOffsiteArchive
	}
	return selected, nil
}
