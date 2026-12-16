package main

import (
	"context"
	"errors"
	"time"
)

func (j *openBaoAuditReplayJournal) compareRestoration(ctx context.Context, c client, plan openBaoAuditReplayPlan,
	restored openBaoAuditRestoration) error {
	if j.record.OriginalRebind || restored.Pod != j.record.Assets["restore-reader"] || restored.Claim != j.record.Assets["restore-claim"] ||
		restored.PV != j.record.Assets["restored-pv"] || restored.Volume != j.record.Assets["restored-volume"] {
		return errOpenBaoAuditArchive
	}
	latest, err := readOpenBaoAuditCompletedRestore(ctx, c, j.record.Run, plan, restored.Restore, restored.Pod, restored.Claim)
	if err != nil || latest != restored {
		return errOpenBaoAuditArchive
	}
	reader, err := c.get(ctx, "pod", restored.Pod.Namespace, restored.Pod.Name, false)
	if err != nil || benchmarkIdentity(reader) != restored.Pod {
		return errOpenBaoAuditArchive
	}
	path := "/api/v1/namespaces/" + restored.Pod.Namespace + "/pods/" + restored.Pod.Name
	if err := c.deleteObserved(ctx, j.record.Source, path, reader); err != nil {
		return err
	}
	if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		return verifyOpenBaoAuditRestoredDetached(ctx, c, restored)
	}); err != nil {
		return err
	}
	original, err := c.readOpenBaoAuditOriginal(ctx, plan.Source.Snapshot.Pod.Name)
	if err != nil || original != plan.Source.Original {
		return errOpenBaoAuditArchive
	}
	if err := j.createAsset(ctx, c, openBaoAuditReplayAsset{"original-claim", "persistentvolumeclaim", plan.OriginalClaim}); err != nil {
		return err
	}
	if err := j.proveReaderAdmission(ctx, c, plan.Policy); err != nil {
		return err
	}
	if err := j.rebindOriginalForComparison(ctx, c, original); err != nil {
		return err
	}
	comparator, err := openBaoAuditComparePod(j.record.Run)
	if err != nil {
		return err
	}
	if err := j.createAsset(ctx, c, openBaoAuditReplayAsset{"comparator", "pod", comparator}); err != nil {
		return err
	}
	var attachment benchmarkResource
	err = waitReadyWithin(ctx, 50*time.Minute, func(ctx context.Context) error {
		id := j.record.Assets["comparator"]
		current, err := c.get(ctx, "pod", id.Namespace, id.Name, false)
		if err != nil || benchmarkIdentity(current) != id || text(current, "status", "phase") == "Failed" ||
			text(current, "status", "phase") == "Succeeded" {
			return errors.Join(errReadinessTerminal, errOpenBaoAuditArchive)
		}
		attachment, err = readOpenBaoAuditComparison(ctx, c, j.record.Run, plan, restored, j.record.Assets["original-claim"], id)
		return err
	})
	if err != nil {
		return err
	}
	return j.recordAsset(ctx, c, "provider-attachment", attachment)
}

func (j *openBaoAuditReplayJournal) rebindOriginalForComparison(ctx context.Context, c client, original openBaoAuditOriginal) error {
	if original != j.record.Evidence.Original {
		return errOpenBaoAuditArchive
	}
	next := j.record
	next.OriginalRebind = true
	if err := j.save(ctx, c, next); err != nil {
		return err
	}
	id := j.record.Assets["original-claim"]
	desired, err := openBaoAuditOriginalClaimAsset(j.record.Run, original)
	if err != nil {
		return err
	}
	var claim object
	if err := waitReadyWithin(ctx, 30*time.Second, func(ctx context.Context) error {
		observed, err := c.get(ctx, "persistentvolumeclaim", id.Namespace, id.Name, false)
		if err != nil || !openBaoAuditOriginalClaimMatches(observed, desired, id) {
			return errors.Join(errReadinessTerminal, errOpenBaoAuditArchive)
		}
		switch text(observed, "status", "phase") {
		case "Pending":
			claim = observed
			return nil
		case "":
			return errOpenBaoAuditArchive
		default:
			return errors.Join(errReadinessTerminal, errOpenBaoAuditArchive)
		}
	}); err != nil {
		return err
	}
	pv, err := c.get(ctx, "persistentvolume", "", original.Disk.PV.Name, false)
	if err != nil {
		return errOpenBaoAuditArchive
	}
	changes, err := openBaoAuditOriginalMountChanges(original, pv, claim, id.Namespace)
	if err != nil || sourceCurrent(ctx, c.run, j.record.Source) != nil || c.verifyOpenBaoAuditOriginalDetached(ctx, original.Disk) != nil {
		return errOpenBaoAuditArchive
	}
	if err := c.patch(ctx, "persistentvolume", "", pv, changes...); err != nil {
		return errOpenBaoAuditArchive
	}
	bound, err := c.get(ctx, "persistentvolume", "", original.Disk.PV.Name, false)
	if err != nil || !openBaoAuditOriginalComparisonPV(bound, original.Disk, id) {
		return errOpenBaoAuditArchive
	}
	return nil
}

func verifyOpenBaoAuditRestoredDetached(ctx context.Context, c client, restored openBaoAuditRestoration) error {
	return verifyFilesystemReplayDetached(ctx, c, restored, errOpenBaoAuditArchive)
}

func verifyFilesystemReplayDetached(ctx context.Context, c client, restored filesystemReplayStorage, refused error) error {
	pod, err := c.get(ctx, "pod", restored.Pod.Namespace, restored.Pod.Name, true)
	if err != nil || pod != nil {
		return refused
	}
	return verifyReplayVolumeDetached(ctx, c, restored.PV, restored.Volume, refused)
}

func verifyReplayVolumeDetached(ctx context.Context, c client, pvID, volumeID benchmarkResource, refused error) error {
	volume, err := c.get(ctx, "volumes.longhorn.io", "longhorn-system", volumeID.Name, false)
	if err != nil || !recoveredNativeObject(volume, "longhorn.io/v1beta2", "Volume", "longhorn-system") || benchmarkIdentity(volume) != volumeID ||
		text(volume, "spec", "dataEngine") != "v2" || verifyBenchmarkDetachedBackendState(volume) != nil {
		return refused
	}
	native, err := c.get(ctx, "volumeattachments.longhorn.io", "longhorn-system", volumeID.Name, false)
	if err != nil || !recoveredNativeObject(native, "longhorn.io/v1beta2", "VolumeAttachment", "longhorn-system") ||
		!recoveredVolumeOwner(native, volume) || text(native, "spec", "volume") != volumeID.Name ||
		!absentOrEmptyMap(value(native, "spec", "attachmentTickets")) || !absentOrEmptyMap(value(native, "status", "attachmentTicketStatuses")) {
		return refused
	}
	attachments, err := c.list(ctx, "volumeattachments.storage.k8s.io", "")
	if err != nil || !recoveredStorageInventory(attachments, "storage.k8s.io/v1", "VolumeAttachment", "") {
		return refused
	}
	for _, attachment := range attachments {
		if text(attachment, "spec", "source", "persistentVolumeName") == pvID.Name {
			return refused
		}
	}
	return nil
}
