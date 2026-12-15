package main

import (
	"context"
	"errors"
	"time"
)

var errKubescapeReplayFailedTransferTerminal = errors.New("the Kubescape restore failed and no related Velero transfer remains in progress")

// Verify the failed Restore's entire related transfer inventory. An absent
// transfer can occur if Velero fails before it starts a file-system restore.
func (c client) verifyKubescapeFailedTransferTerminal(ctx context.Context, r kubescapeReplayRecord,
	assets kubescapeReplayAssets, restore object,
) error {
	storage := filesystemReplayStorage{Restore: r.asset("restore"), Claim: r.asset("claim")}
	if !filesystemReplayRestoreMatches(restore, assets.Restore.restore, storage.Restore, kubescapeReplayOwner, r.Request.Run) ||
		!stageResourceMatches(storage.Claim, kubescapeReplayClaim, storage.Restore.Name) {
		return errKubescapeReplayReadback
	}
	if r.Attachment != nil {
		storage.Pod = r.Attachment.Pod
	}
	related, err := readKubescapeRelatedVeleroTransfers(ctx, c, storage, benchmarkResource{})
	if err != nil {
		return err
	}
	switch text(restore, "status", "phase") {
	case "FailedValidation":
		if len(related) == 0 {
			return nil
		}
	case "Failed", "PartiallyFailed":
		if _, err := time.Parse(time.RFC3339, text(restore, "status", "completionTimestamp")); err == nil {
			if len(related) == 0 || len(related) == 1 && kubescapeFailedTransferMatches(r, assets, restore, storage, related[0]) {
				return nil
			}
		}
	}
	return errKubescapeReplayReadback
}

func kubescapeFailedTransferMatches(r kubescapeReplayRecord, assets kubescapeReplayAssets, restore object,
	storage filesystemReplayStorage, transfer object,
) bool {
	pod := benchmarkResource{
		Name:      text(transfer, "spec", "pod", "name"),
		Namespace: text(transfer, "spec", "pod", "namespace"),
		UID:       text(transfer, "spec", "pod", "uid"),
	}
	source := r.Archive.Source
	if !stageResourceMatches(pod, source.Pod.Name, storage.Restore.Name) || pod.UID == source.Pod.UID ||
		pod.UID == storage.Claim.UID || pod.UID == storage.Restore.UID ||
		storage.Pod != (benchmarkResource{}) && storage.Pod != pod ||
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
