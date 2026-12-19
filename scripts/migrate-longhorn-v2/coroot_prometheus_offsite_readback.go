package main

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"time"
)

type corootPrometheusOffsiteData struct {
	Restore, Transfer, Pod, Claim, PV, Volume, Attachment benchmarkResource
	Process                                               string
}

func (c client) verifyCorootPrometheusReplayHistory(ctx context.Context, run, helper string, source corootPrometheusOffsiteArchive,
	restore, pod, claim benchmarkResource, disks []cnpgRecoveryDiskBinding,
) (corootPrometheusOffsiteData, error) {
	var zero corootPrometheusOffsiteData
	if c.context != "admin@prod" || !validCorootPrometheusHistoryTime(source.History.Time) ||
		!retentionDigest.MatchString(source.History.Digest) || source.History.Series < 1 || source.History.Samples < source.History.Series {
		return zero, errCorootPrometheusOffsiteArchive
	}
	assets, err := corootPrometheusOffsiteAssets(run, source, helper)
	if err != nil {
		return zero, err
	}
	before, err := c.readCorootPrometheusReplay(ctx, run, helper, source, assets, restore, pod, claim, disks)
	if err != nil {
		return zero, err
	}
	history, err := readCorootPrometheusReplayHistory(ctx, run, before.Pod, source.History.Time)
	if err != nil {
		return zero, err
	}
	if history != source.History {
		return zero, errors.Join(errReadinessTerminal, errCorootPrometheusHistory)
	}
	after, err := c.readCorootPrometheusReplay(ctx, run, helper, source, assets, restore, pod, claim, disks)
	if err != nil || before != after {
		return zero, errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	return after, nil
}

func (c client) readCorootPrometheusReplay(ctx context.Context, run, helper string, source corootPrometheusOffsiteArchive,
	assets filesystemReplayManifests, restoreID, podID, claimID benchmarkResource, disks []cnpgRecoveryDiskBinding,
) (corootPrometheusOffsiteData, error) {
	var zero corootPrometheusOffsiteData
	namespace := corootPrometheusReplayPrefix + run
	if !stageResourceMatches(restoreID, namespace, "velero") ||
		!stageResourceMatches(podID, source.Pod.Name, namespace) ||
		!stageResourceMatches(claimID, corootPrometheusReplayClaim, namespace) {
		return zero, errCorootPrometheusOffsiteArchive
	}
	restore, err := c.get(ctx, "restores.velero.io", "velero", restoreID.Name, false)
	if err != nil || !corootPrometheusOffsiteRestoreMatches(restore, assets.restore, restoreID, run) {
		return zero, errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	transfers, err := c.list(ctx, "podvolumerestores.velero.io", "velero")
	if err != nil {
		return zero, err
	}
	transfer, err := qualifyCorootPrometheusOffsiteTransfer(restore, podID, claimID, source, transfers)
	if err != nil {
		return zero, err
	}
	pod, err := c.get(ctx, "pod", namespace, podID.Name, false)
	node := text(pod, "spec", "nodeName")
	if err != nil || node == "" || benchmarkIdentity(pod) != podID || !recoveredNativeObject(pod, "v1", "Pod", namespace) {
		return zero, errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	desired := corootPrometheusOffsitePod(run, helper, source, restoreID)
	expected, topologyErr := c.expectedCopyPodTopology(ctx, pod, desired, node)
	process := corootPrometheusOffsiteProcess(pod, helper)
	if topologyErr != nil || process == "" ||
		!reflect.DeepEqual(value(pod, "spec", "nodeSelector"), value(desired, "spec", "nodeSelector")) ||
		!matchStorageCopyVolumePodShape(pod, expected, namespace, corootPrometheusReplayOwner) {
		return zero, errors.Join(topologyErr, errCorootPrometheusOffsiteArchive)
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", namespace, claimID.Name, false)
	if err != nil || benchmarkIdentity(claim) != claimID ||
		text(claim, "metadata", "labels", corootPrometheusReplayOwner) != run ||
		text(claim, "metadata", "labels", "velero.io/exclude-from-backup") != "true" ||
		value(claim, "metadata", "ownerReferences") != nil ||
		value(claim, "spec", "dataSource") != nil || value(claim, "spec", "dataSourceRef") != nil {
		return zero, errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	sizeGiB := (source.Backup.Bytes+recoveryGiB-1)/recoveryGiB + 2
	size, bytes := strconv.FormatUint(sizeGiB, 10)+"Gi", strconv.FormatUint(sizeGiB*recoveryGiB, 10)
	if text(claim, "spec", "resources", "requests", "storage") != size {
		return zero, errCorootPrometheusOffsiteArchive
	}
	pv, volume, err := readQualifiedV2Attachment(ctx, c, claim, node, namespace, size, bytes, disks, errCorootPrometheusOffsiteArchive)
	if err != nil {
		return zero, err
	}
	attachments, err := c.list(ctx, "volumeattachments.storage.k8s.io", "")
	attachment, attachErr := rustFSExactAttachment(attachments, pv.Name, node)
	if err != nil || attachErr != nil {
		return zero, errors.Join(err, attachErr, errCorootPrometheusOffsiteArchive)
	}
	return corootPrometheusOffsiteData{Restore: restoreID, Transfer: transfer, Pod: podID, Claim: claimID,
		PV: pv, Volume: volume, Attachment: benchmarkIdentity(attachment), Process: process}, nil
}

func corootPrometheusOffsiteRestoreMatches(restore, desired object, id benchmarkResource, run string) bool {
	return filesystemReplayRestoreMatches(restore, desired, id, corootPrometheusReplayOwner, run)
}

const filesystemReplaySchedule = "storage.platform.devantler.tech/replay-source-schedule"

func filesystemReplayRestoreMatches(restore, desired object, id benchmarkResource, owner, run string) bool {
	if !recoveredNativeObject(restore, "velero.io/v1", "Restore", "velero") || benchmarkIdentity(restore) != id ||
		text(restore, "metadata", "labels", owner) != run ||
		text(restore, "metadata", "labels", "velero.io/exclude-from-backup") != "true" ||
		value(restore, "metadata", "ownerReferences") != nil {
		return false
	}
	actual, expected := valueObject(restore, "spec"), valueObject(desired, "spec")
	schedule := text(desired, "metadata", "annotations", filesystemReplaySchedule)
	if text(restore, "metadata", "annotations", filesystemReplaySchedule) != schedule {
		return false
	}
	phase := text(restore, "status", "phase")
	size := len(expected)
	// Velero fills scheduleName from the selected Backup after validation.
	// Keep backupName as the only source specified when creating the Restore.
	if added, present := actual["scheduleName"]; present {
		if schedule == "" || added != schedule {
			return false
		}
		size++
	} else if schedule != "" && phase != "" && phase != "New" && phase != "FailedValidation" {
		return false
	}
	if len(expected) == 0 || len(actual) != size {
		return false
	}
	for field, want := range expected {
		if field == "excludedResources" {
			if restoredResourceExclusionsMatch(actual[field], want) {
				continue
			}
			// A GET immediately after creation can precede Velero's defaults.
			// A started transfer must already have the exact appended exclusions.
			if phase != "" && phase != "New" && phase != "FailedValidation" {
				return false
			}
		}
		if !reflect.DeepEqual(actual[field], want) {
			return false
		}
	}
	return true
}

func corootPrometheusOffsitePod(run, helper string, source corootPrometheusOffsiteArchive, restore benchmarkResource) object {
	podSpec := corootPrometheusOffsiteTransferSpec(helper)
	value(podSpec, "initContainers").([]any)[0].(object)["args"] = []any{restore.UID}
	return object{"apiVersion": "v1", "kind": "Pod", "metadata": object{
		"name": source.Pod.Name, "namespace": restore.Name,
		"labels": object{corootPrometheusReplayOwner: run, "velero.io/exclude-from-backup": "true",
			"velero.io/backup-name": source.Backup.Parent.Name, "velero.io/restore-name": restore.Name}},
		"spec": podSpec}
}

func corootPrometheusOffsiteProcess(pod object, helper string) string {
	return filesystemReplayProcess(pod, helper, "prometheus", corootPrometheusImage)
}

func filesystemReplayProcess(pod object, helper, name, imageID string) string {
	if text(pod, "status", "phase") != "Running" || !ready(valueObject(pod, "status")) ||
		text(pod, "spec", "serviceAccountName") != "default" {
		return ""
	}
	init, _ := value(pod, "status", "initContainerStatuses").([]any)
	containers, _ := value(pod, "status", "containerStatuses").([]any)
	if len(init) != 1 || len(containers) != 1 {
		return ""
	}
	restoreWait, _ := init[0].(object)
	ended := valueObject(restoreWait, "state", "terminated")
	_, durationErr := time.Parse(time.RFC3339Nano, text(ended, "finishedAt"))
	if durationErr != nil || text(restoreWait, "name") != "restore-wait" || text(restoreWait, "imageID") != helper ||
		value(restoreWait, "restartCount") != float64(0) || text(ended, "reason") != "Completed" || value(ended, "exitCode") != float64(0) {
		return ""
	}
	process, _ := containers[0].(object)
	id := text(process, "containerID")
	_, startupErr := time.Parse(time.RFC3339Nano, text(process, "state", "running", "startedAt"))
	if startupErr != nil || text(process, "name") != name || text(process, "imageID") != imageID ||
		value(process, "ready") != true || value(process, "restartCount") != float64(0) || !postgresContainerID.MatchString(id) {
		return ""
	}
	return id
}
