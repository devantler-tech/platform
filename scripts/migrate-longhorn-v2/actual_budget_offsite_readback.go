package main

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"
)

type actualBudgetOffsiteRecoveryTarget struct {
	Restore, Pod, Claim benchmarkResource
}

type actualBudgetOffsiteData struct {
	Target                           actualBudgetOffsiteRecoveryTarget
	Transfer, PV, Volume, Attachment benchmarkResource
	Process                          string
}

func actualBudgetOffsiteReplayPod(run, helper string, source actualBudgetOffsiteObservation, restore benchmarkResource) object {
	podSpec := actualBudgetOffsiteReplayPodSpec(helper)
	podSpec["initContainers"].([]any)[0].(object)["args"] = []any{restore.UID}
	return object{"apiVersion": "v1", "kind": "Pod", "metadata": object{
		"name": source.Archived.Pod.Name, "namespace": restore.Name,
		"labels": object{actualBudgetReplayOwner: run, "velero.io/exclude-from-backup": "true",
			"velero.io/backup-name": source.Backup.Parent.Name, "velero.io/restore-name": restore.Name}},
		"spec": podSpec}
}

func actualBudgetOffsiteProcess(pod object, helper string) string {
	containers, _ := value(pod, "status", "containerStatuses").([]any)
	if len(containers) != 1 {
		return ""
	}
	status, _ := containers[0].(object)
	imageID := text(status, "imageID")
	_, digest, _ := strings.Cut(actualBudgetProofImage, "@")
	if !strings.HasSuffix(imageID, "@"+digest) {
		return ""
	}
	return filesystemReplayProcess(pod, helper, "verify", imageID)
}

func (c client) verifyActualBudgetOffsitePayload(ctx context.Context, run, helper string, source actualBudgetOffsiteObservation,
	assets filesystemReplayManifests, target actualBudgetOffsiteRecoveryTarget, disks []cnpgRecoveryDiskBinding,
) (actualBudgetOffsiteData, error) {
	var zero actualBudgetOffsiteData
	before, err := c.readActualBudgetOffsiteReplay(ctx, run, helper, source, assets, target, disks)
	if err != nil {
		return zero, err
	}
	log, err := c.kubectl(ctx, nil, "-n", target.Pod.Namespace, "logs", target.Pod.Name, "-c", "verify", "--limit-bytes=4096")
	if err != nil {
		return zero, err
	}
	switch strings.TrimSpace(string(log)) {
	case "ACTUAL_BUDGET_RESTORED_CONTENT=VERIFIED":
	case "ACTUAL_BUDGET_RESTORED_CONTENT=CLIENT_DECRYPTION_REQUIRED":
		return zero, errors.Join(errReadinessTerminal, errors.New("the isolated Actual Budget archive needs client-side decryption"))
	default:
		return zero, errActualBudgetOffsiteSource
	}
	after, err := c.readActualBudgetOffsiteReplay(ctx, run, helper, source, assets, target, disks)
	if err != nil || after != before {
		return zero, errors.Join(err, errActualBudgetOffsiteSource)
	}
	return after, nil
}

func (c client) readActualBudgetOffsiteReplay(ctx context.Context, run, helper string, source actualBudgetOffsiteObservation,
	assets filesystemReplayManifests, target actualBudgetOffsiteRecoveryTarget, disks []cnpgRecoveryDiskBinding,
) (actualBudgetOffsiteData, error) {
	var zero actualBudgetOffsiteData
	namespace := actualBudgetReplayNamespacePrefix + run
	if !stageResourceMatches(target.Restore, namespace, "velero") ||
		!stageResourceMatches(target.Pod, source.Archived.Pod.Name, namespace) ||
		!stageResourceMatches(target.Claim, actualBudgetReplayClaim, namespace) ||
		target.Pod.UID == source.Archived.Pod.UID || target.Claim.UID == source.Claim.UID || !source.Backup.valid() {
		return zero, errActualBudgetOffsiteSource
	}
	restore, err := c.get(ctx, "restores.velero.io", "velero", target.Restore.Name, false)
	if err != nil || !filesystemReplayRestoreMatches(restore, assets.restore, target.Restore, actualBudgetReplayOwner, run) ||
		cleanVeleroResult(restore) != nil {
		return zero, errors.Join(err, errActualBudgetOffsiteSource)
	}
	transfers, err := c.list(ctx, "podvolumerestores.velero.io", "velero")
	if err != nil {
		return zero, err
	}
	transfer, err := uniqueFilesystemRestoreTransfer(restore, target.Pod, target.Claim, filesystemRestorePayload{
		Namespace: actualBudgetNamespace, Volume: "data", Location: source.Backup.Location.Name,
		Snapshot: source.Backup.Snapshot, Bytes: source.Backup.Bytes, MaxBytes: defaultFilesystemBackupBytes + 2*recoveryGiB,
	}, transfers, errActualBudgetOffsiteSource)
	if err != nil {
		return zero, err
	}
	pod, err := c.get(ctx, "pod", namespace, target.Pod.Name, false)
	node := text(pod, "spec", "nodeName")
	if err != nil || node == "" || benchmarkIdentity(pod) != target.Pod || !recoveredNativeObject(pod, "v1", "Pod", namespace) {
		return zero, errors.Join(err, errActualBudgetOffsiteSource)
	}
	desired := actualBudgetOffsiteReplayPod(run, helper, source, target.Restore)
	expected, err := c.expectedCopyPodTopology(ctx, pod, desired, node)
	process := actualBudgetOffsiteProcess(pod, helper)
	containers, _ := value(pod, "spec", "containers").([]any)
	if err != nil || process == "" || len(containers) != 1 {
		return zero, errors.Join(err, errActualBudgetOffsiteSource)
	}
	verifier, _ := containers[0].(object)
	if text(verifier, "workingDir") != "/app" || !reflect.DeepEqual(value(pod, "spec", "nodeSelector"), value(desired, "spec", "nodeSelector")) ||
		!matchStorageCopyVolumePodShape(pod, expected, namespace, actualBudgetReplayOwner) {
		return zero, errActualBudgetOffsiteSource
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", namespace, target.Claim.Name, false)
	if err != nil || benchmarkIdentity(claim) != target.Claim ||
		text(claim, "metadata", "labels", actualBudgetReplayOwner) != run ||
		text(claim, "metadata", "labels", "velero.io/exclude-from-backup") != "true" ||
		value(claim, "metadata", "ownerReferences") != nil ||
		value(claim, "spec", "dataSource") != nil || value(claim, "spec", "dataSourceRef") != nil {
		return zero, errors.Join(err, errActualBudgetOffsiteSource)
	}
	sizeGiB := (source.Backup.Bytes+recoveryGiB-1)/recoveryGiB + 2
	size, bytes := strconv.FormatUint(sizeGiB, 10)+"Gi", strconv.FormatUint(sizeGiB*recoveryGiB, 10)
	if text(claim, "spec", "resources", "requests", "storage") != size {
		return zero, errActualBudgetOffsiteSource
	}
	pv, volume, err := readQualifiedV2Attachment(ctx, c, claim, node, namespace, size, bytes, disks, errActualBudgetOffsiteSource)
	if err != nil || pv.UID == source.PV.UID || volume.UID == source.Volume.UID {
		return zero, errors.Join(err, errActualBudgetOffsiteSource)
	}
	attachments, err := c.list(ctx, "volumeattachments.storage.k8s.io", "")
	if err != nil {
		return zero, err
	}
	attachment, err := rustFSExactAttachment(attachments, pv.Name, node)
	if err != nil {
		return zero, err
	}
	return actualBudgetOffsiteData{
		Target: target, Transfer: transfer, Process: process, PV: pv, Volume: volume, Attachment: benchmarkIdentity(attachment),
	}, nil
}
