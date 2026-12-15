package main

import (
	"context"
	"errors"
	"time"
)

var errKubescapeReplayFailedTransferTerminal = errors.New("the Kubescape recovery failed and its related Velero transfers reached a terminal state")

// Verify the entire related transfer inventory after a failed Restore or a
// failed verifier. The latter requires one successfully completed transfer.
func (c client) readKubescapeFailedTransfer(ctx context.Context, r kubescapeReplayRecord,
	assets kubescapeReplayAssets, restore object, storage filesystemReplayStorage,
) (object, error) {
	if !filesystemReplayRestoreMatches(restore, assets.Restore.restore, storage.Restore, kubescapeReplayOwner, r.Request.Run) ||
		!stageResourceMatches(storage.Claim, kubescapeReplayClaim, storage.Restore.Name) {
		return nil, errKubescapeReplayReadback
	}
	related, err := readKubescapeRelatedVeleroTransfers(ctx, c, storage, benchmarkResource{})
	if err != nil {
		return nil, err
	}
	switch text(restore, "status", "phase") {
	case "FailedValidation":
		if len(related) == 0 {
			return nil, nil
		}
	case "Failed", "PartiallyFailed":
		if _, err := time.Parse(time.RFC3339, text(restore, "status", "completionTimestamp")); err == nil {
			if len(related) == 0 {
				return nil, nil
			}
			if len(related) == 1 && kubescapeFailedTransferMatches(r, assets, restore, storage, related[0]) {
				return related[0], nil
			}
		}
	case "Completed":
		if cleanVeleroResult(restore) == nil && len(related) == 1 &&
			kubescapeFailedTransferMatches(r, assets, restore, storage, related[0]) &&
			filesystemRestoredPayload(related[0], restore, storage.Pod, storage.Claim, kubescapeRestorePayload(r.Archive.Source, assets)) {
			return related[0], nil
		}
	}
	return nil, errKubescapeReplayReadback
}

func kubescapeFailedTransferMatches(r kubescapeReplayRecord, assets kubescapeReplayAssets, restore object,
	storage filesystemReplayStorage, transfer object,
) bool {
	pod := kubescapeTransferPod(transfer)
	source := r.Archive.Source
	if !stageResourceMatches(pod, source.Pod.Name, storage.Restore.Name) || pod.UID == source.Pod.UID ||
		pod.UID == storage.Claim.UID || pod.UID == storage.Restore.UID ||
		storage.Pod.UID != "" && storage.Pod != pod ||
		benchmarkIdentity(transfer).UID == source.Backup.Transfer.UID ||
		value(transfer, "metadata", "labels", "velero.io/expose-on-going") != nil ||
		!filesystemRestorePayloadMatches(transfer, restore, pod, storage.Claim, kubescapeRestorePayload(source, assets)) {
		return false
	}
	completed := text(transfer, "status", "completionTimestamp")
	_, timestampErr := time.Parse(time.RFC3339, completed)
	switch text(transfer, "status", "phase") {
	case "Completed", "Canceled":
		return timestampErr == nil
	case "Failed":
		// Velero v1.18.4 can fail during preparation before setting a
		// completion timestamp or starting its filesystem data path.
		return timestampErr == nil || value(transfer, "status", "completionTimestamp") == nil &&
			text(transfer, "status", "message") == "timeout on preparing PVR"
	default:
		return false
	}
}

func kubescapeTransferPod(transfer object) benchmarkResource {
	return benchmarkResource{
		Name:      text(transfer, "spec", "pod", "name"),
		Namespace: text(transfer, "spec", "pod", "namespace"),
		UID:       text(transfer, "spec", "pod", "uid"),
	}
}

func verifyKubescapeTransferExposureAbsent(ctx context.Context, c client, transfer benchmarkResource) error {
	if transfer == (benchmarkResource{}) {
		return nil
	}
	if !stageResourceMatches(transfer, transfer.Name, "velero") || !kubeName.MatchString(transfer.Name) || len(transfer.Name) > 247 {
		return errKubescapeReplayReadback
	}
	// Velero v1.18.4 can record a terminal phase before retiring the exposer
	// Pod and cache. The PVR name identifies both and suffices to find a
	// retained cache PV after its claim has gone away.
	cache := transfer.Name + "-cache"
	for _, target := range [...]struct{ kind, name string }{{"pod", transfer.Name}, {"persistentvolumeclaim", cache}} {
		current, err := c.get(ctx, target.kind, transfer.Namespace, target.name, true)
		if err != nil || current != nil {
			return errors.Join(err, errKubescapeReplayReadback)
		}
	}
	pvs, err := c.list(ctx, "persistentvolumes", "")
	if err != nil || pvs == nil || !recoveredStorageInventory(pvs, "v1", "PersistentVolume", "") {
		return errors.Join(err, errKubescapeReplayReadback)
	}
	for _, pv := range pvs {
		if text(pv, "spec", "claimRef", "namespace") == transfer.Namespace && text(pv, "spec", "claimRef", "name") == cache {
			return errKubescapeReplayReadback
		}
	}
	volumes, err := c.list(ctx, "volumes.longhorn.io", "longhorn-system")
	if err != nil || volumes == nil || !recoveredStorageInventory(volumes, "longhorn.io/v1beta2", "Volume", "longhorn-system") {
		return errors.Join(err, errKubescapeReplayReadback)
	}
	for _, volume := range volumes {
		if text(volume, "status", "kubernetesStatus", "namespace") == transfer.Namespace &&
			text(volume, "status", "kubernetesStatus", "pvcName") == cache {
			return errKubescapeReplayReadback
		}
	}
	return nil
}
