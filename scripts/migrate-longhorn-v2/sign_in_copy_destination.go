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

func matchesDetachedSignInStorage(pv, volume object, r signInCopyRecord) bool {
	return recoveredNativeObject(pv, "v1", "PersistentVolume", "") && benchmarkIdentity(pv) == r.PV &&
		text(pv, "status", "phase") == "Bound" && text(pv, "spec", "storageClassName") == "longhorn-v2" &&
		text(pv, "spec", "capacity", "storage") == signInCopySize &&
		text(pv, "spec", "claimRef", "uid") == r.Target.UID && text(pv, "spec", "claimRef", "name") == r.Target.Name &&
		text(pv, "spec", "claimRef", "namespace") == signInCopyNamespace &&
		text(pv, "spec", "persistentVolumeReclaimPolicy") == "Retain" &&
		text(pv, "spec", "csi", "driver") == "driver.longhorn.io" && text(pv, "spec", "csi", "volumeHandle") == r.Volume.Name &&
		recoveredNativeObject(volume, "longhorn.io/v1beta2", "Volume", "longhorn-system") && benchmarkIdentity(volume) == r.Volume &&
		text(volume, "spec", "dataEngine") == "v2" && text(volume, "spec", "size") == signInCopyBytes &&
		verifyBenchmarkDetachedBackendState(volume) == nil
}

func (j signInCopyJournal) proveDetachedCopy(ctx context.Context) error {
	r := j.record
	if r.PV == (benchmarkResource{}) || r.Volume == (benchmarkResource{}) {
		return errSignInCopyJournal
	}
	original, err := observeSignInCopySource(ctx, j.c, r.Confirmation)
	if err != nil || original != r.Original {
		return errors.Join(err, errSignInCopySource)
	}
	if err := observeSignInCopyQuiescence(ctx, j.c); err != nil {
		return err
	}
	claim, err := j.c.get(ctx, "persistentvolumeclaim", signInCopyNamespace, signInCopyTarget, false)
	if err != nil {
		return err
	}
	return j.proveDetachedTarget(ctx, claim)
}

func (j signInCopyJournal) proveDetachedTarget(ctx context.Context, claim object) error {
	r := j.record
	name := text(claim, "spec", "volumeName")
	if benchmarkIdentity(claim) != r.Target || !matchesSignInCopyClaim(claim, signInCopyClaim(r.Run, r.Source)) ||
		text(claim, "status", "phase") != "Bound" || name != "pvc-"+r.Target.UID {
		return errSignInTransfer
	}
	pv, err := j.c.get(ctx, "persistentvolume", "", name, false)
	if err != nil || r.PV != (benchmarkResource{}) && r.PV != benchmarkIdentity(pv) {
		return errors.Join(err, errSignInTransfer)
	}
	volume, err := j.c.get(ctx, "volumes.longhorn.io", "longhorn-system", name, false)
	if err != nil || r.Volume != (benchmarkResource{}) && r.Volume != benchmarkIdentity(volume) {
		return errors.Join(err, errSignInTransfer)
	}
	r.PV, r.Volume = benchmarkIdentity(pv), benchmarkIdentity(volume)
	if err != nil || !matchesDetachedSignInStorage(pv, volume, r) {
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
