package main

import (
	"context"
	"encoding/json"

	"github.com/devantler-tech/platform/internal/strictjson"
)

type openBaoAuditOriginal struct {
	Journal        benchmarkResource
	Disk           openBaoProviderDisk
	Serving        openBaoAuditSource
	ClaimReference string
}

func bindOpenBaoAuditOriginal(journal object, member string, current openBaoAuditSource) (openBaoProviderDisk, error) {
	var zero openBaoProviderDisk
	payload := []byte(text(journal, "data", "record"))
	var record openBaoPairRecord
	if !knownOpenBaoMember(member) || !recoveredNativeObject(journal, "v1", "ConfigMap", openBaoPairJournalNamespace) ||
		text(journal, "metadata", "name") != openBaoPairJournalName(member) ||
		strictjson.Validate(payload, nil) != nil || json.Unmarshal(payload, &record) != nil || !record.valid() ||
		record.Plan.Input.Member != member || record.Phase != openBaoPairReady || record.RolledBack ||
		text(journal, "metadata", "annotations", openBaoCopyFenceOwner) != record.Plan.Run+":"+record.Plan.Source {
		return zero, errOpenBaoAuditArchive
	}
	audit := record.Destinations[1]
	if current.Claim != record.Successors[1] || current.PV != audit.DestinationPV || current.Volume != audit.DestinationVolume ||
		audit.Source != record.Plan.Original.Disks[1] {
		return zero, errOpenBaoAuditArchive
	}
	return audit.Source, nil
}

func (c client) readOpenBaoAuditOriginal(ctx context.Context, member string) (openBaoAuditOriginal, error) {
	var zero openBaoAuditOriginal
	if c.readProviderVolume == nil || !knownOpenBaoMember(member) {
		return zero, errOpenBaoAuditArchive
	}
	current, err := c.readOpenBaoAuditSource(ctx, member)
	if err != nil {
		return zero, err
	}
	name := openBaoPairJournalName(member)
	journal, err := c.get(ctx, "configmap", openBaoPairJournalNamespace, name, false)
	if err != nil {
		return zero, err
	}
	disk, err := bindOpenBaoAuditOriginal(journal, member, current)
	if err != nil {
		return zero, err
	}
	pvs, err := c.list(ctx, "persistentvolumes", "")
	if err != nil || !recoveredStorageInventory(pvs, "v1", "PersistentVolume", "") {
		return zero, errOpenBaoAuditArchive
	}
	old := uniqueOpenBaoObject(pvs, disk.PV.Name)
	if !openBaoRetainedReleasedPV(old, disk.PV, disk.PVC, "hcloud", hetznerCSIDriver, disk.ProviderHandle, disk.Bytes) ||
		text(old, "spec", "csi", "fsType") != "ext4" || value(old, "spec", "mountOptions") != nil {
		return zero, errOpenBaoAuditArchive
	}
	claimRef, err := json.Marshal(valueObject(old, "spec", "claimRef"))
	if err != nil {
		return zero, errOpenBaoAuditArchive
	}
	for _, pv := range pvs {
		if text(pv, "spec", "csi", "driver") == hetznerCSIDriver &&
			text(pv, "spec", "csi", "volumeHandle") == disk.ProviderHandle && benchmarkIdentity(pv) != disk.PV {
			return zero, errOpenBaoAuditArchive
		}
	}
	claims, err := c.list(ctx, "persistentvolumeclaims", "*")
	if err != nil || claims == nil {
		return zero, errOpenBaoAuditArchive
	}
	for _, claim := range claims {
		if !recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", text(claim, "metadata", "namespace")) ||
			text(claim, "metadata", "namespace") == "" || text(claim, "spec", "volumeName") == disk.PV.Name {
			return zero, errOpenBaoAuditArchive
		}
	}
	if err := c.verifyOpenBaoAuditOriginalDetached(ctx, disk); err != nil {
		return zero, err
	}
	stillServing, err := c.readOpenBaoAuditSource(ctx, member)
	if err != nil || stillServing != current {
		return zero, errOpenBaoAuditArchive
	}
	after, err := c.get(ctx, "configmap", openBaoPairJournalNamespace, name, false)
	bound, bindErr := bindOpenBaoAuditOriginal(after, member, current)
	if err != nil || bindErr != nil || bound != disk || benchmarkIdentity(after) != benchmarkIdentity(journal) ||
		text(after, "metadata", "resourceVersion") != text(journal, "metadata", "resourceVersion") {
		return zero, errOpenBaoAuditArchive
	}
	currentPV, err := c.get(ctx, "persistentvolume", "", disk.PV.Name, false)
	if err != nil || benchmarkIdentity(currentPV) != disk.PV ||
		text(currentPV, "metadata", "resourceVersion") != text(old, "metadata", "resourceVersion") {
		return zero, errOpenBaoAuditArchive
	}
	return openBaoAuditOriginal{Journal: benchmarkIdentity(journal), Disk: disk, Serving: current, ClaimReference: string(claimRef)}, nil
}

func (c client) verifyOpenBaoAuditOriginalDetached(ctx context.Context, disk openBaoProviderDisk) error {
	if c.readProviderVolume == nil {
		return errOpenBaoAuditArchive
	}
	attachments, err := c.list(ctx, "volumeattachments.storage.k8s.io", "")
	if err != nil || !recoveredStorageInventory(attachments, "storage.k8s.io/v1", "VolumeAttachment", "") {
		return errOpenBaoAuditArchive
	}
	for _, attachment := range attachments {
		if text(attachment, "spec", "source", "persistentVolumeName") == disk.PV.Name || benchmarkIdentity(attachment) == disk.Attachment {
			return errOpenBaoAuditArchive
		}
	}
	provider, err := c.readProviderVolume(ctx, disk.ProviderHandle)
	if err != nil || !openBaoProviderVolumeDetached([]object{provider}, disk) {
		return errOpenBaoAuditArchive
	}
	return nil
}
