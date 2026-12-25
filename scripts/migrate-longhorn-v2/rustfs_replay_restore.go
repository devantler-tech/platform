package main

import (
	"context"
	"errors"
	"strconv"
	"time"
)

func (j *rustFSReplayJournal) restore(ctx context.Context, c client, plan rustFSReplayPlan) error {
	record := j.record
	observation, digest, err := c.observeRustFSV2Replay(ctx, record.Run, record.Source, record.CutoverRun)
	if err != nil || observation != record.Observation || digest != record.Confirmation {
		return errRustFSReplayScope
	}
	runtime, err := captureNativeRestoreVelero(ctx, c, record.Source)
	if err != nil || runtime != plan.Runtime {
		return errRustFSReplayScope
	}
	size := text(plan.Assets.claim, "spec", "resources", "requests", "storage")
	allocation := temporaryV2Activation{c: c, source: record.Source, owner: record.Run, pools: c.inventoryPools}
	storage, err := allocation.recoveryClaimStorage(ctx, size)
	if err != nil || !recoveryJSONEqual(storage, plan.Storage) {
		return errRustFSReplayScope
	}
	if err := j.proveAdmission(ctx, c, plan); err != nil {
		return err
	}
	if err := j.create(ctx, c, rustFSReplayAsset{"restore", "restores.velero.io", plan.Assets.restore}); err != nil {
		return err
	}
	return waitReadyWithin(ctx, 75*time.Minute, func(ctx context.Context) error {
		restore := j.record.resource("restore")
		current, err := c.get(ctx, "restores.velero.io", restore.Namespace, restore.Name, false)
		if err != nil || !rustFSReplayRestoreMatches(current, plan.Assets.restore, record.Run, restore) {
			return errors.Join(errReadinessTerminal, errRustFSReplayScope)
		}
		allocated, err := j.observeAllocation(ctx, c, plan)
		phase := text(current, "status", "phase")
		if oldOpenBaoAuditRestoreFinished(phase) && cleanVeleroResult(current) != nil {
			return errors.Join(errReadinessTerminal, errRustFSReplayScope)
		}
		if err != nil {
			return err
		}
		if !allocated || phase != "Completed" {
			return errRustFSReplayScope
		}
		pod := j.record.resource("transfer-pod")
		claim := j.record.resource("claim")
		helper := "docker.io/velero/velero@sha256:" + record.HelperDigest
		transfer, err := c.rustFSReadCompletedReplay(ctx, record.Run, helper, record.Observation.Archive,
			plan.Assets, restore, pod, claim)
		if err != nil {
			return err
		}
		if err := j.add(ctx, c, "transfer", transfer); err != nil {
			return errors.Join(errReadinessTerminal, err)
		}
		return nil
	})
}

// Record allocation before the archive result. A failed transfer can still
// leave an owned reader and a provisioned Retain volume.
func (j *rustFSReplayJournal) observeAllocation(ctx context.Context, c client, plan rustFSReplayPlan) (bool, error) {
	if j.record.resource("volume").UID != "" {
		return true, nil
	}
	restore := j.record.resource("restore")
	claimID := j.record.resource("claim")
	scope := j.record.Observation.Archive
	pod, err := c.get(ctx, "pod", restore.Name, scope.Pod.Name, true)
	if err != nil {
		return false, err
	}
	podReceipt := j.record.resource("transfer-pod")
	if pod == nil {
		if podReceipt.UID != "" {
			return false, errors.Join(errReadinessTerminal, errRustFSReplayScope)
		}
		return false, nil
	}
	if podReceipt.UID == "" {
		podReceipt = benchmarkIdentity(pod)
		helper := "docker.io/velero/velero@sha256:" + j.record.HelperDigest
		desired := rustFSReplayTransferPod(j.record.Run, helper, scope, restore)
		if !c.matchesRustFSReplayAsset(ctx, pod, desired, podReceipt, j.record.Run) ||
			text(pod, "metadata", "labels", "velero.io/backup-name") != scope.Backup.Parent.Name ||
			text(pod, "metadata", "labels", "velero.io/restore-name") != restore.Name {
			return false, errors.Join(errReadinessTerminal, errRustFSReplayScope)
		}
		if err := j.add(ctx, c, "transfer-pod", podReceipt); err != nil {
			return false, errors.Join(errReadinessTerminal, err)
		}
	} else if benchmarkIdentity(pod) != podReceipt {
		return false, errors.Join(errReadinessTerminal, errRustFSReplayScope)
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", claimID.Namespace, claimID.Name, false)
	if err != nil || benchmarkIdentity(claim) != claimID {
		return false, errors.Join(errReadinessTerminal, errRustFSReplayScope)
	}
	if text(claim, "status", "phase") == "Pending" {
		return false, nil
	}
	name := "pvc-" + claimID.UID
	pv, err := c.get(ctx, "persistentvolume", "", name, false)
	if err != nil {
		return false, err
	}
	volume, err := c.get(ctx, "volumes.longhorn.io", rustFSReplayJournalNamespace, name, false)
	if err != nil {
		return false, err
	}
	if !rustFSReplayAllocationMatches(j.record.Run, claim, pv, volume, plan.Assets.claim, "Retain") {
		return false, errors.Join(errReadinessTerminal, errRustFSReplayScope)
	}
	if prior := j.record.resource("pv"); prior.UID == "" {
		if err := j.add(ctx, c, "pv", benchmarkIdentity(pv)); err != nil {
			return false, errors.Join(errReadinessTerminal, err)
		}
	} else if prior != benchmarkIdentity(pv) {
		return false, errors.Join(errReadinessTerminal, errRustFSReplayScope)
	}
	if err := j.add(ctx, c, "volume", benchmarkIdentity(volume)); err != nil {
		return false, errors.Join(errReadinessTerminal, err)
	}
	return true, nil
}

func rustFSReplayAllocationMatches(run string, claim, pv, volume, desired object, reclaim string) bool {
	return filesystemReplayAllocationMatches(run, rustFSReplayNamespacePrefix+run, rustFSReplayClaim, rustFSReplayOwner,
		claim, pv, volume, desired, reclaim)
}

func filesystemReplayAllocationMatches(run, namespace, claimName, owner string, claim, pv, volume, desired object, reclaim string) bool {
	id := benchmarkIdentity(claim)
	name := "pvc-" + id.UID
	size := text(desired, "spec", "resources", "requests", "storage")
	bytes := providerVolumeBytes(size)
	return validCanonicalRunID(run) && bytes > 0 && (reclaim == "Retain" || reclaim == "Delete") &&
		recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", namespace) &&
		stageResourceMatches(id, claimName, namespace) &&
		text(claim, "metadata", "labels", owner) == run &&
		text(claim, "metadata", "labels", "velero.io/exclude-from-backup") == "true" &&
		text(claim, "status", "phase") == "Bound" && text(claim, "status", "capacity", "storage") == size &&
		text(claim, "spec", "resources", "requests", "storage") == size &&
		text(claim, "spec", "volumeName") == name && text(claim, "spec", "storageClassName") == "longhorn-v2" &&
		providerRWOFilesystem(claim) && recoveredNativeObject(pv, "v1", "PersistentVolume", "") &&
		text(pv, "metadata", "name") == name && text(pv, "status", "phase") == "Bound" &&
		text(pv, "spec", "capacity", "storage") == size &&
		text(pv, "spec", "persistentVolumeReclaimPolicy") == reclaim &&
		text(pv, "spec", "storageClassName") == "longhorn-v2" && providerRWOFilesystem(pv) &&
		text(pv, "spec", "csi", "driver") == "driver.longhorn.io" &&
		text(pv, "spec", "csi", "volumeHandle") == name &&
		text(pv, "spec", "claimRef", "uid") == id.UID && text(pv, "spec", "claimRef", "name") == id.Name &&
		text(pv, "spec", "claimRef", "namespace") == namespace &&
		recoveredNativeObject(volume, "longhorn.io/v1beta2", "Volume", "longhorn-system") &&
		text(volume, "metadata", "name") == name && text(volume, "spec", "dataEngine") == "v2" &&
		text(volume, "spec", "size") == strconv.FormatUint(bytes, 10) &&
		text(volume, "status", "kubernetesStatus", "pvcName") == id.Name &&
		text(volume, "status", "kubernetesStatus", "pvName") == name &&
		text(volume, "status", "kubernetesStatus", "namespace") == namespace
}
