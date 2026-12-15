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
		pod.UID == source.Pod.UID || claim.UID == source.Claim.UID || !source.Backup.valid() {
		return zero, errCorootPrometheusOffsiteArchive
	}
	payload := filesystemRestorePayload{Namespace: corootPrometheusNamespace, Volume: "data",
		Location: source.Backup.Location.Name, Snapshot: source.Backup.Snapshot, Bytes: source.Backup.Bytes, MaxBytes: 12 * recoveryGiB}
	selected := filesystemReplayTransfer(restore, pod, claim, payload, transfers)
	if selected == zero {
		return zero, errCorootPrometheusOffsiteArchive
	}
	return selected, nil
}
