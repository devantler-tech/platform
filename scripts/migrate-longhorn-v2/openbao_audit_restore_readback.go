package main

import (
	"context"
	"reflect"
	"time"
)

const (
	openBaoAuditRestoreReceipt = "OPENBAO_AUDIT_RESTORE=READABLE\n"
	openBaoAuditCompareReceipt = "OPENBAO_AUDIT_REPLAY=VERIFIED originalPrefix=COMPLETE writes=0\n"
)

func openBaoAuditRestoreMatches(current, desired object, identity benchmarkResource) bool {
	name := text(desired, "metadata", "name")
	owner := text(desired, "metadata", "labels", openBaoAuditRestoreOwner)
	if !validCanonicalRunID(owner) || name != openBaoAuditRestoreNamespacePrefix+owner ||
		!recoveredNativeObject(current, "velero.io/v1", "Restore", "velero") || benchmarkIdentity(current) != identity ||
		identity.Name != name || text(current, "metadata", "labels", openBaoAuditRestoreOwner) != owner ||
		value(current, "metadata", "ownerReferences") != nil {
		return false
	}
	spec := valueObject(desired, "spec")
	actual := valueObject(current, "spec")
	if len(actual) != len(spec) {
		return false
	}
	for field, expected := range spec {
		if field == "excludedResources" && restoredResourceExclusionsMatch(actual[field], expected) {
			continue
		}
		if !reflect.DeepEqual(actual[field], expected) {
			return false
		}
	}
	return true
}

func openBaoAuditRestoreReader(run string, source openBaoAuditSnapshot, helper string, restore benchmarkResource) object {
	namespace := openBaoAuditRestoreNamespacePrefix + run
	if !validCanonicalRunID(run) || !stageResourceMatches(restore, namespace, "velero") || !nativeRestoreUID(restore.UID) {
		return nil
	}
	spec := openBaoAuditRestorePodSpec(helper)
	value(spec, "initContainers").([]any)[0].(object)["args"] = []any{restore.UID}
	return object{"apiVersion": "v1", "kind": "Pod", "metadata": object{"name": source.Pod.Name, "namespace": namespace,
		"labels": object{openBaoAuditRestoreOwner: run, "velero.io/exclude-from-backup": "true",
			"velero.io/backup-name": source.Backup.Name, "velero.io/restore-name": restore.Name}}, "spec": spec}
}

// Keep the successful verifier running while proving its storage attachment.
// The receipt and the scheduled Pod must describe the same isolated reader.
func openBaoAuditReaderMatches(pod, desired, node object, identity benchmarkResource, log []byte, receipt string) bool {
	if desired == nil || !nativeRestoreUID(identity.UID) || benchmarkIdentity(pod) != identity ||
		text(pod, "status", "phase") != "Running" || !ready(valueObject(pod, "status")) ||
		text(pod, "spec", "serviceAccountName") != "default" ||
		!reflect.DeepEqual(value(pod, "spec", "nodeSelector"), value(desired, "spec", "nodeSelector")) ||
		!recoveredNativeObject(pod, "v1", "Pod", identity.Namespace) || string(log) != receipt {
		return false
	}
	hostname := text(pod, "spec", "nodeName")
	if hostname == "" {
		return false
	}
	expected, err := copyPodDesiredTopology(pod, desired, node, hostname)
	if err != nil || !matchStorageCopyVolumePodShape(pod, expected, identity.Namespace, openBaoAuditRestoreOwner) {
		return false
	}
	statuses, _ := value(pod, "status", "containerStatuses").([]any)
	if len(statuses) != 1 {
		return false
	}
	process, _ := statuses[0].(object)
	_, err = time.Parse(time.RFC3339, text(process, "state", "running", "startedAt"))
	return err == nil && text(process, "name") == "verify" && value(process, "ready") == true &&
		value(process, "restartCount") == float64(0) && text(process, "containerID") != ""
}

type filesystemReplayStorage struct {
	Restore, Pod, Claim, PV, Volume benchmarkResource
}

type openBaoAuditRestoration = filesystemReplayStorage

func readOpenBaoAuditCompletedRestore(ctx context.Context, c client, run string, plan openBaoAuditReplayPlan,
	restoreID, podID, claimID benchmarkResource) (openBaoAuditRestoration, error) {
	var zero openBaoAuditRestoration
	snapshot := plan.Source.Snapshot
	helper := "docker.io/velero/velero@sha256:" + plan.Runtime.Digest
	desiredPod := openBaoAuditRestoreReader(run, snapshot, helper, restoreID)
	if desiredPod == nil || !stageResourceMatches(podID, snapshot.Pod.Name, restoreID.Name) ||
		!stageResourceMatches(claimID, openBaoAuditRestoreClaim, restoreID.Name) {
		return zero, errOpenBaoAuditArchive
	}
	restore, err := c.get(ctx, "restores.velero.io", restoreID.Namespace, restoreID.Name, false)
	if err != nil || !openBaoAuditRestoreMatches(restore, plan.Assets.restore, restoreID) || cleanVeleroResult(restore) != nil {
		return zero, errOpenBaoAuditArchive
	}
	transfers, err := c.list(ctx, "podvolumerestores.velero.io", restoreID.Namespace)
	if err != nil || transfers == nil || !recoveredStorageInventory(transfers, "velero.io/v1", "PodVolumeRestore", restoreID.Namespace) ||
		verifyOpenBaoAuditRestoreTransfer(restore, podID, claimID, snapshot, transfers) != nil {
		return zero, errOpenBaoAuditArchive
	}
	reader, err := readOpenBaoAuditRunningReader(ctx, c, podID, desiredPod, openBaoAuditRestoreReceipt)
	if err != nil {
		return zero, err
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", claimID.Namespace, claimID.Name, false)
	if err != nil || benchmarkIdentity(claim) != claimID {
		return zero, errOpenBaoAuditArchive
	}
	pv, volume, err := readOpenBaoAuditRestoredStorage(ctx, c, claim, plan.Assets.claim, snapshot, reader.worker(), plan.Storage.Disks)
	if err != nil {
		return zero, err
	}
	if err := reader.recheck(ctx, c); err != nil {
		return zero, err
	}
	return openBaoAuditRestoration{Restore: restoreID, Pod: podID, Claim: claimID, PV: pv, Volume: volume}, nil
}

func readOpenBaoAuditComparison(ctx context.Context, c client, run string, plan openBaoAuditReplayPlan,
	restored openBaoAuditRestoration, originalClaim, comparator benchmarkResource) (benchmarkResource, error) {
	var zero benchmarkResource
	desired, err := openBaoAuditComparePod(run)
	if err != nil || !stageResourceMatches(comparator, openBaoAuditCompareName, text(desired, "metadata", "namespace")) ||
		!stageResourceMatches(restored.Claim, openBaoAuditRestoreClaim, comparator.Namespace) || originalClaim == restored.Claim {
		return zero, errOpenBaoAuditArchive
	}
	snapshot := plan.Source.Snapshot
	serving, err := c.readOpenBaoAuditSource(ctx, snapshot.Pod.Name)
	if err != nil || serving != plan.Source.Original.Serving {
		return zero, errOpenBaoAuditArchive
	}
	reader, err := readOpenBaoAuditRunningReader(ctx, c, comparator, desired, openBaoAuditCompareReceipt)
	if err != nil {
		return zero, err
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", restored.Claim.Namespace, restored.Claim.Name, false)
	if err != nil || benchmarkIdentity(claim) != restored.Claim {
		return zero, errOpenBaoAuditArchive
	}
	pv, volume, err := readOpenBaoAuditRestoredStorage(ctx, c, claim, plan.Assets.claim, snapshot, reader.worker(), plan.Storage.Disks)
	if err != nil || pv != restored.PV || volume != restored.Volume || pv == plan.Source.Original.Disk.PV {
		return zero, errOpenBaoAuditArchive
	}
	attachment, err := readOpenBaoAuditOriginalAttachment(ctx, c, plan, originalClaim, reader.node)
	if err != nil {
		return zero, err
	}
	if err := reader.recheck(ctx, c); err != nil {
		return zero, err
	}
	current, err := c.readOpenBaoAuditSource(ctx, snapshot.Pod.Name)
	if err != nil || current != serving {
		return zero, errOpenBaoAuditArchive
	}
	return attachment, nil
}

type openBaoAuditReader struct {
	pod, node, desired object
	log                []byte
	receipt            string
}

func readOpenBaoAuditRunningReader(ctx context.Context, c client, id benchmarkResource, desired object, receipt string) (openBaoAuditReader, error) {
	var zero openBaoAuditReader
	pod, err := c.get(ctx, "pod", id.Namespace, id.Name, false)
	if err != nil || benchmarkIdentity(pod) != id || text(pod, "spec", "nodeName") == "" {
		return zero, errOpenBaoAuditArchive
	}
	node, err := c.get(ctx, "node", "", text(pod, "spec", "nodeName"), false)
	if err != nil {
		return zero, errOpenBaoAuditArchive
	}
	log, err := c.kubectl(ctx, nil, "logs", id.Name, "--namespace="+id.Namespace, "--container=verify", "--limit-bytes=512")
	if err != nil || !openBaoAuditReaderMatches(pod, desired, node, id, log, receipt) {
		return zero, errOpenBaoAuditArchive
	}
	return openBaoAuditReader{pod: pod, node: node, desired: desired, log: log, receipt: receipt}, nil
}

func (r openBaoAuditReader) worker() string {
	return text(r.pod, "spec", "nodeName")
}

func (r openBaoAuditReader) recheck(ctx context.Context, c client) error {
	id := benchmarkIdentity(r.pod)
	after, err := c.get(ctx, "pod", id.Namespace, id.Name, false)
	if err != nil || text(after, "spec", "nodeName") != r.worker() ||
		!openBaoAuditReaderMatches(after, r.desired, r.node, id, r.log, r.receipt) ||
		!reflect.DeepEqual(value(after, "status", "containerStatuses"), value(r.pod, "status", "containerStatuses")) {
		return errOpenBaoAuditArchive
	}
	return nil
}
