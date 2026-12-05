package main

import (
	"context"
	"errors"
	"strconv"
)

func (j corootClickHouseCutoverJournal) verifyCopyInputs(ctx context.Context, node string, disks []cnpgRecoveryDiskBinding) error {
	r := j.record
	if err := j.verifyServingPeer(ctx); err != nil {
		return err
	}
	pods, err := j.client.list(ctx, "pods", corootClickHouseNamespace)
	if err != nil || !corootClickHouseCopyIsSoleConsumer(pods, r, node) {
		return errors.Join(errReadinessTerminal, err, errCorootClickHouseCutover)
	}
	binding := r.Rebind
	original, err := j.client.get(ctx, "persistentvolumeclaim", corootClickHouseNamespace, binding.OriginalClaim.Name, false)
	if err != nil || !recoveredNativeObject(original, "v1", "PersistentVolumeClaim", corootClickHouseNamespace) ||
		benchmarkIdentity(original) != binding.OriginalClaim || !providerRWOFilesystem(original) ||
		text(original, "status", "phase") != "Bound" || text(original, "spec", "volumeName") != binding.OriginalPV.Name ||
		text(original, "status", "capacity", "storage") != corootClickHouseDataSize {
		return errors.Join(errReadinessTerminal, err, errCorootClickHouseCutover)
	}
	sourcePV, err := j.client.get(ctx, "persistentvolume", "", binding.OriginalPV.Name, false)
	if err != nil || !keeperRetainedPVBinding(sourcePV, binding.OriginalPV, binding.OriginalClaim, "hcloud", hetznerCSIDriver, binding.ProviderID) ||
		text(sourcePV, "status", "phase") != "Bound" || text(sourcePV, "spec", "capacity", "storage") != corootClickHouseDataSize {
		return errors.Join(errReadinessTerminal, err, errCorootClickHouseCutover)
	}
	attachments, err := j.client.list(ctx, "volumeattachments.storage.k8s.io", "")
	if err != nil || !corootClickHouseCopySourceAttached(attachments, binding.OriginalPV.Name, node) {
		return errors.Join(err, errCorootClickHouseCutover)
	}
	if err := j.verifyProviderAttached(ctx, node); err != nil {
		return err
	}
	target, err := j.client.get(ctx, "persistentvolumeclaim", corootClickHouseNamespace, binding.StagedClaim.Name, false)
	if err != nil || benchmarkIdentity(target) != binding.StagedClaim ||
		text(target, "spec", "volumeName") != binding.DestinationPV.Name {
		return errors.Join(errReadinessTerminal, err, errCorootClickHouseCutover)
	}
	pv, volume, err := readQualifiedV2Attachment(ctx, j.client, target, node, corootClickHouseNamespace,
		corootClickHouseDataSize, strconv.FormatUint(35*recoveryGiB, 10), disks, errCorootClickHouseCutover)
	if err != nil || pv != binding.DestinationPV || volume != binding.Destination {
		return errors.Join(err, errCorootClickHouseCutover)
	}
	return nil
}

func corootClickHouseCopyIsSoleConsumer(pods []object, r corootClickHouseCutoverRecord, node string) bool {
	member := r.Stage.Before.Members[r.Stage.Ordinal]
	count := 0
	for _, pod := range pods {
		original := podReferencesClaim(pod, r.Rebind.OriginalClaim.Name)
		staged := podReferencesClaim(pod, r.Rebind.StagedClaim.Name)
		if text(pod, "metadata", "name") == member.Pod.Name {
			return false
		}
		if !original && !staged {
			continue
		}
		if !original || !staged || benchmarkIdentity(pod) != r.CopyPod ||
			!recoveredNativeObject(pod, "v1", "Pod", corootClickHouseNamespace) || text(pod, "spec", "nodeName") != node {
			return false
		}
		count++
	}
	return count == 1
}

func corootClickHouseCopySourceAttached(attachments []object, pv, node string) bool {
	count := 0
	for _, attachment := range attachments {
		if text(attachment, "spec", "source", "persistentVolumeName") != pv {
			continue
		}
		if !recoveredNativeObject(attachment, "storage.k8s.io/v1", "VolumeAttachment", "") ||
			text(attachment, "spec", "attacher") != hetznerCSIDriver || text(attachment, "spec", "nodeName") != node ||
			value(attachment, "status", "attached") != true {
			return false
		}
		count++
	}
	return count == 1
}
