package main

import (
	"context"
	"maps"
	"reflect"
	"strconv"
)

// Capture the disposable identities independently of the payload proof. The
// Velero restore may fail while its reader and the allocated volume still exist.
func (j *openBaoAuditReplayJournal) observeRestoreAllocation(ctx context.Context, c client, assets openBaoAuditRecoveryAssets, source string) (bool, error) {
	record := j.record
	if record.Assets["restored-volume"].UID != "" {
		return true, nil
	}
	restore, claimID := record.Assets["restore"], record.Assets["restore-claim"]
	snapshot := record.Evidence.Snapshot
	helper := "docker.io/velero/velero@sha256:" + record.HelperDigest
	desiredReader := openBaoAuditRestoreReader(record.Run, snapshot, helper, restore)
	if desiredReader == nil || record.Pending != "" || !record.valid() {
		return false, errOpenBaoAuditArchive
	}
	parent, err := c.get(ctx, "restores.velero.io", restore.Namespace, restore.Name, false)
	if err != nil || !openBaoAuditRestoreMatches(parent, assets.restore, restore) {
		return false, errOpenBaoAuditArchive
	}
	readerID := record.Assets["restore-reader"]
	reader, err := c.get(ctx, "pod", restore.Name, snapshot.Pod.Name, true)
	if err != nil {
		return false, err
	}
	if reader == nil && readerID.UID == "" {
		return false, nil
	}
	if reader != nil {
		id := benchmarkIdentity(reader)
		if !nativeRestoreUID(id.UID) || id.UID == snapshot.Pod.UID || (readerID.UID != "" && readerID != id) {
			return false, errOpenBaoAuditArchive
		}
		if readerID.UID == "" {
			nodeName := text(reader, "spec", "nodeName")
			var node object
			if nodeName != "" {
				node, err = c.get(ctx, "node", "", nodeName, false)
				if err != nil {
					return false, err
				}
			}
			shape, err := copyPodDesiredTopology(reader, desiredReader, node, nodeName)
			if err != nil || !matchStorageCopyVolumePodShape(reader, shape, restore.Name, openBaoAuditRestoreOwner) ||
				text(reader, "spec", "serviceAccountName") != "default" ||
				!reflect.DeepEqual(value(reader, "spec", "nodeSelector"), value(desiredReader, "spec", "nodeSelector")) {
				return false, errOpenBaoAuditArchive
			}
			record.Assets = maps.Clone(record.Assets)
			if id.UID == j.identity.UID || record.Assets.record(record.Run, snapshot.Pod.Name, "restore-reader", id) != nil {
				return false, errOpenBaoAuditArchive
			}
			if err := j.saveFrom(ctx, c, source, record); err != nil {
				return false, err
			}
		}
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", claimID.Namespace, claimID.Name, false)
	if err != nil || benchmarkIdentity(claim) != claimID {
		return false, errOpenBaoAuditArchive
	}
	if text(claim, "status", "phase") == "Pending" {
		return false, nil
	}
	if !openBaoAuditRestoredClaimMatches(claim, assets.claim, snapshot) {
		return false, errOpenBaoAuditArchive
	}
	name := "pvc-" + claimID.UID
	pv, err := c.get(ctx, "persistentvolume", "", name, false)
	if err != nil {
		return false, err
	}
	volume, err := c.get(ctx, "volumes.longhorn.io", "longhorn-system", name, false)
	if err != nil {
		return false, err
	}
	if !openBaoAuditAllocatedBackendMatches(claim, pv, volume, record.Evidence) {
		return false, errOpenBaoAuditArchive
	}
	record.Assets = maps.Clone(record.Assets)
	pvID, volumeID := benchmarkIdentity(pv), benchmarkIdentity(volume)
	if pvID.UID == j.identity.UID || volumeID.UID == j.identity.UID ||
		record.Assets.record(record.Run, snapshot.Pod.Name, "restored-pv", pvID) != nil ||
		record.Assets.record(record.Run, snapshot.Pod.Name, "restored-volume", volumeID) != nil {
		return false, errOpenBaoAuditArchive
	}
	if err := j.saveFrom(ctx, c, source, record); err != nil {
		return false, err
	}
	return true, nil
}

func openBaoAuditAllocatedBackendMatches(claim, pv, volume object, evidence openBaoAuditReplaySource) bool {
	id := benchmarkIdentity(claim)
	name := "pvc-" + id.UID
	pvID, volumeID := benchmarkIdentity(pv), benchmarkIdentity(volume)
	capacity := text(claim, "status", "capacity", "storage")
	bytes := strconv.FormatUint(((evidence.Snapshot.Bytes+recoveryGiB-1)/recoveryGiB+2)*recoveryGiB, 10)
	reclaim := text(pv, "spec", "persistentVolumeReclaimPolicy")
	return recoveredNativeObject(pv, "v1", "PersistentVolume", "") && nativeRestoreUID(pvID.UID) &&
		pvID.Name == name && pvID != evidence.Original.Disk.PV && pvID != evidence.Original.Serving.PV &&
		text(pv, "status", "phase") == "Bound" && text(pv, "spec", "storageClassName") == "longhorn-v2" &&
		text(pv, "spec", "capacity", "storage") == capacity && (reclaim == "Retain" || reclaim == "Delete") &&
		providerRWOFilesystem(pv) && text(pv, "spec", "csi", "driver") == "driver.longhorn.io" &&
		text(pv, "spec", "csi", "volumeHandle") == name && text(pv, "spec", "claimRef", "uid") == id.UID &&
		text(pv, "spec", "claimRef", "name") == id.Name && text(pv, "spec", "claimRef", "namespace") == id.Namespace &&
		recoveredNativeObject(volume, "longhorn.io/v1beta2", "Volume", "longhorn-system") && nativeRestoreUID(volumeID.UID) &&
		volumeID.Name == name && volumeID != evidence.Original.Serving.Volume &&
		text(volume, "spec", "dataEngine") == "v2" && text(volume, "spec", "size") == bytes &&
		text(volume, "status", "kubernetesStatus", "namespace") == id.Namespace &&
		text(volume, "status", "kubernetesStatus", "pvcName") == id.Name &&
		text(volume, "status", "kubernetesStatus", "pvName") == name
}
