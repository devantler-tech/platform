package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
)

const recoverCorootPrometheusReplayOperation = "recover-coroot-prometheus-offsite"

type corootPrometheusReplayRecovery struct {
	Run, Source, Confirmation string
}

func authorizeCorootPrometheusReplayRecovery(getenv func(string) string) (corootPrometheusReplayRecovery, error) {
	var zero corootPrometheusReplayRecovery
	confirmation := getenv("LONGHORN_V2_CONFIRM")
	fields := strings.Split(confirmation, ":")
	if len(fields) != 4 || fields[0] != recoverCorootPrometheusReplayOperation ||
		getenv("LONGHORN_V2_OPERATION") != recoverCorootPrometheusReplayOperation ||
		getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" ||
		!validBenchmarkOwner(fields[1], fields[2]) || fields[1] == getenv("GITHUB_RUN_ID") ||
		!retentionDigest.MatchString(fields[3]) {
		return zero, errCorootPrometheusOffsiteArchive
	}
	return corootPrometheusReplayRecovery{Run: fields[1], Source: fields[2], Confirmation: fields[3]},
		authorizeWorkflow(getenv, confirmation)
}

func readInterruptedCorootPrometheusReplay(ctx context.Context, c client, request corootPrometheusReplayRecovery) (
	corootPrometheusReplayJournalState, error,
) {
	var zero corootPrometheusReplayJournalState
	if c.context != "admin@prod" || !retentionDigest.MatchString(request.Confirmation) {
		return zero, errCorootPrometheusOffsiteArchive
	}
	prior, err := readFinishedMigrationRunAttempt(ctx, c, request.Run, request.Source, true)
	if err != nil || prior.Path != ".github/workflows/prepare-longhorn-v2-node.yaml" {
		return zero, errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	switch prior.Conclusion {
	case "failure", "cancelled", "timed_out":
	default:
		return zero, errCorootPrometheusOffsiteArchive
	}
	journal, err := readCorootPrometheusReplayJournal(ctx, c, request.Run)
	if err != nil || journal.Attempt.Source != request.Source || journal.Attempt.Confirmation != request.Confirmation {
		return zero, errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	return journal, nil
}

func readCorootPrometheusReplayJournal(ctx context.Context, c client, run string) (corootPrometheusReplayJournalState, error) {
	var zero corootPrometheusReplayJournalState
	if !validCanonicalRunID(run) {
		return zero, errCorootPrometheusOffsiteArchive
	}
	cm, err := c.get(ctx, "configmap", "longhorn-system", corootPrometheusReplayAttemptPrefix+run, false)
	raw := text(cm, "data", "record")
	var attempt corootPrometheusReplayAttempt
	if err != nil || raw == "" || len(raw) > 24<<10 || json.Unmarshal([]byte(raw), &attempt) != nil ||
		attempt.Run != run {
		return zero, errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	journal := corootPrometheusReplayJournalState{ID: benchmarkIdentity(cm), Attempt: attempt}
	seen, err := journal.readback(ctx, c)
	if err != nil || text(seen, "metadata", "resourceVersion") != text(cm, "metadata", "resourceVersion") {
		return zero, errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	return journal, nil
}

func checkCorootPrometheusReplayTransfersStopped(
	j corootPrometheusReplayJournalState, restore, expected object, restoreID benchmarkResource, transfers []object,
) error {
	namespace := corootPrometheusReplayPrefix + j.Attempt.Run
	claim := j.Attempt.asset("claim")
	if !recoveredStorageInventory(transfers, "velero.io/v1", "PodVolumeRestore", "velero") ||
		restore != nil && (!corootPrometheusOffsiteRestoreMatches(restore, expected, restoreID, j.Attempt.Run) ||
			!oldOpenBaoAuditRestoreFinished(text(restore, "status", "phase"))) ||
		restore == nil && restoreID != (benchmarkResource{}) {
		return errCorootPrometheusOffsiteArchive
	}
	source := j.Attempt.Observation.Archive
	related := 0
	for _, transfer := range transfers {
		labels, spec := valueObject(transfer, "metadata", "labels"), valueObject(transfer, "spec")
		if text(spec, "pod", "namespace") != namespace && text(labels, "velero.io/restore-name") != namespace &&
			(restoreID.UID == "" || text(labels, "velero.io/restore-uid") != restoreID.UID) &&
			(claim.UID == "" || text(labels, "velero.io/pvc-uid") != claim.UID) {
			continue
		}
		related++
		if related != 1 || restore == nil || !controlledBy(transfer, restore) ||
			!oldOpenBaoAuditRestoreFinished(text(transfer, "status", "phase")) ||
			text(spec, "pod", "namespace") != namespace || text(spec, "pod", "name") != source.Pod.Name ||
			text(labels, "velero.io/pvc-uid") != claim.UID || claim.UID == "" ||
			text(spec, "volume") != "data" || text(spec, "snapshotID") != source.Backup.Snapshot {
			return errCorootPrometheusOffsiteArchive
		}
	}
	return nil
}

// A failed Velero object remains useful diagnostic evidence after its scratch
// has disappeared. Only the exact terminal attempt with a retirement receipt
// may be ignored by the next replay's clean-scope gate.
func (c client) retiredCorootPrometheusReplayReceipt(ctx context.Context, item object, kind, currentRun string) bool {
	name := text(item, "metadata", "name")
	if kind == "PodVolumeRestore" {
		name = text(item, "metadata", "labels", "velero.io/restore-name")
	}
	run, exact := strings.CutPrefix(name, corootPrometheusReplayPrefix)
	if !exact || !validCanonicalRunID(run) || !oldOpenBaoAuditRestoreFinished(text(item, "status", "phase")) {
		return false
	}
	j, err := readCorootPrometheusReplayJournal(ctx, c, run)
	a := j.Attempt
	if err != nil || a.Retirement == nil || !a.Retirement.Complete && run != currentRun || a.asset("restore").UID == "" {
		return false
	}
	if kind == "Restore" && benchmarkIdentity(item) != a.asset("restore") {
		return false
	}
	helper := "docker.io/velero/velero@sha256:" + a.HelperDigest
	assets, err := corootPrometheusOffsiteAssets(a.Run, a.Observation.Archive, helper)
	if err != nil || j.verifyCorootPrometheusReplayTransfersStopped(ctx, c, assets) != nil {
		return false
	}
	if kind == "PodVolumeRestore" {
		current, err := c.get(ctx, "podvolumerestores.velero.io", "velero", text(item, "metadata", "name"), false)
		if err != nil || benchmarkIdentity(current) != benchmarkIdentity(item) ||
			text(current, "metadata", "resourceVersion") != text(item, "metadata", "resourceVersion") ||
			text(current, "spec", "pod", "namespace") != name ||
			text(current, "metadata", "labels", "velero.io/restore-uid") != a.asset("restore").UID {
			return false
		}
	}
	return j.verifyCorootPrometheusReplayBackendAbsent(ctx, c) == nil
}
