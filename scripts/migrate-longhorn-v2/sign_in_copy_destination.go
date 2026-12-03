package main

import (
	"context"
	"errors"
	"slices"
)

func (j signInCopyJournal) readCopyStorage(ctx context.Context, disks []cnpgRecoveryDiskBinding) (benchmarkResource, benchmarkResource, error) {
	var zero benchmarkResource
	r := j.record
	target := retentionTarget{namespace: signInCopyNamespace, claim: signInCopyOriginal, digest: r.Confirmation}
	source, err := j.c.observeRetainedSource(ctx, target)
	if err != nil || benchmarkIdentity(source) != r.Original || text(source, "spec", "persistentVolumeReclaimPolicy") != "Retain" {
		return zero, zero, errors.Join(err, errSignInCopySource)
	}
	volume, err := j.c.get(ctx, "volumes.longhorn.io", "longhorn-system", r.Original.Name, false)
	if err != nil || !recoveredNativeObject(volume, "longhorn.io/v1beta2", "Volume", "longhorn-system") ||
		text(volume, "spec", "dataEngine") != "v1" || text(volume, "spec", "size") != signInCopyBytes ||
		text(volume, "status", "state") != "attached" || text(volume, "status", "robustness") != "healthy" ||
		text(volume, "status", "currentNodeID") != r.Node || text(volume, "spec", "nodeID") != r.Node {
		return zero, zero, errors.Join(err, errSignInCopySource)
	}
	claim, err := j.c.get(ctx, "persistentvolumeclaim", signInCopyNamespace, signInCopyTarget, false)
	if err != nil || benchmarkIdentity(claim) != r.Target || !matchesSignInCopyClaim(claim, signInCopyClaim(r.Run, r.Source)) {
		return zero, zero, errors.Join(err, errSignInTransfer)
	}
	return readQualifiedV2Attachment(ctx, j.c, claim, r.Node, signInCopyNamespace, signInCopySize, signInCopyBytes, disks, errSignInTransfer)
}

func (j signInCopyJournal) proveDetachedCopy(ctx context.Context) error {
	r := j.record
	original, err := observeSignInCopySource(ctx, j.c, r.Confirmation)
	if err != nil || original != r.Original {
		return errors.Join(err, errSignInCopySource)
	}
	if err := observeSignInCopyQuiescence(ctx, j.c); err != nil {
		return err
	}
	claim, err := j.c.get(ctx, "persistentvolumeclaim", signInCopyNamespace, signInCopyTarget, false)
	if err != nil || benchmarkIdentity(claim) != r.Target || !matchesSignInCopyClaim(claim, signInCopyClaim(r.Run, r.Source)) ||
		text(claim, "status", "phase") != "Bound" || text(claim, "spec", "volumeName") != r.PV.Name {
		return errors.Join(err, errSignInTransfer)
	}
	pv, err := j.c.get(ctx, "persistentvolume", "", r.PV.Name, false)
	if err != nil || benchmarkIdentity(pv) != r.PV || text(pv, "spec", "claimRef", "uid") != r.Target.UID ||
		text(pv, "spec", "persistentVolumeReclaimPolicy") != "Retain" || text(pv, "spec", "csi", "volumeHandle") != r.Volume.Name {
		return errors.Join(err, errSignInTransfer)
	}
	volume, err := j.c.get(ctx, "volumes.longhorn.io", "longhorn-system", r.Volume.Name, false)
	if err != nil || benchmarkIdentity(volume) != r.Volume || text(volume, "spec", "dataEngine") != "v2" ||
		verifyBenchmarkDetachedBackendState(volume) != nil {
		return errors.Join(err, errSignInTransfer)
	}
	tickets, err := j.c.get(ctx, "volumeattachments.longhorn.io", "longhorn-system", r.Volume.Name, false)
	if err != nil || !recoveredNativeObject(tickets, "longhorn.io/v1beta2", "VolumeAttachment", "longhorn-system") ||
		text(tickets, "spec", "volume") != r.Volume.Name || !absentOrEmptyMap(value(tickets, "spec", "attachmentTickets")) ||
		!absentOrEmptyMap(value(tickets, "status", "attachmentTicketStatuses")) {
		return errors.Join(err, errSignInTransfer)
	}
	attachments, err := j.c.list(ctx, "volumeattachments.storage.k8s.io", "")
	if err != nil || !recoveredStorageInventory(attachments, "storage.k8s.io/v1", "VolumeAttachment", "") ||
		slices.ContainsFunc(attachments, func(item object) bool {
			return text(item, "spec", "source", "persistentVolumeName") == r.PV.Name ||
				text(item, "spec", "source", "inlineVolumeSpec", "csi", "volumeHandle") == r.Volume.Name
		}) {
		return errors.Join(err, errSignInTransfer)
	}
	return nil
}
