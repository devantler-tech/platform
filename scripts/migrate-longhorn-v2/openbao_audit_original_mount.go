package main

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
)

const openBaoAuditOriginalClaim = "original-audit"

func openBaoAuditOriginalClaimAsset(run string, source openBaoAuditOriginal) (object, error) {
	disk := source.Disk
	member, audit := strings.CutPrefix(disk.PVC.Name, "audit-")
	var reference object
	if !validCanonicalRunID(run) || disk.Bytes != 40*recoveryGiB || !audit || !knownOpenBaoMember(member) ||
		!stageResourceMatches(disk.PVC, disk.PVC.Name, openBaoNamespace) || !stageResourceMatches(disk.PV, disk.PV.Name, "") ||
		!kubeName.MatchString(disk.PV.Name) || json.Unmarshal([]byte(source.ClaimReference), &reference) != nil ||
		text(reference, "name") != disk.PVC.Name || text(reference, "namespace") != disk.PVC.Namespace || text(reference, "uid") != disk.PVC.UID {
		return nil, errOpenBaoAuditArchive
	}
	return object{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": object{
		"name": openBaoAuditOriginalClaim, "namespace": openBaoAuditRestoreNamespacePrefix + run,
		"labels": object{openBaoAuditRestoreOwner: run, "velero.io/exclude-from-backup": "true"},
	}, "spec": object{"accessModes": []any{"ReadWriteOnce"}, "volumeMode": "Filesystem", "volumeName": disk.PV.Name,
		"storageClassName": "hcloud", "resources": object{"requests": object{"storage": "40Gi"}}}}, nil
}

func openBaoAuditOriginalClaimMatches(claim, desired object, identity benchmarkResource) bool {
	return stageResourceMatches(identity, openBaoAuditOriginalClaim, text(desired, "metadata", "namespace")) &&
		recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", identity.Namespace) && benchmarkIdentity(claim) == identity &&
		value(claim, "metadata", "ownerReferences") == nil &&
		reflect.DeepEqual(value(claim, "metadata", "labels"), value(desired, "metadata", "labels")) &&
		reflect.DeepEqual(value(claim, "spec"), value(desired, "spec"))
}

// The mutation caller must first bind the absent attachments and the exact
// retained provider disk, and must journal the original claimRef and PV UID.
func openBaoAuditOriginalMountChanges(source openBaoAuditOriginal, pv, scratch object, namespace string) ([]object, error) {
	disk := source.Disk
	run, isolated := strings.CutPrefix(namespace, openBaoAuditRestoreNamespacePrefix)
	desired, err := openBaoAuditOriginalClaimAsset(run, source)
	claimRef := valueObject(pv, "spec", "claimRef")
	rawRef, marshalErr := json.Marshal(claimRef)
	claim := benchmarkIdentity(scratch)
	if !isolated || err != nil || marshalErr != nil || string(rawRef) != source.ClaimReference ||
		!openBaoRetainedReleasedPV(pv, disk.PV, disk.PVC, "hcloud", hetznerCSIDriver, disk.ProviderHandle, disk.Bytes) ||
		text(pv, "spec", "csi", "fsType") != "ext4" || value(pv, "spec", "mountOptions") != nil ||
		!openBaoAuditOriginalClaimMatches(scratch, desired, claim) || text(scratch, "status", "phase") != "Pending" {
		return nil, errOpenBaoAuditArchive
	}
	return []object{
		{"op": "test", "path": "/spec/persistentVolumeReclaimPolicy", "value": "Retain"},
		{"op": "test", "path": "/spec/claimRef", "value": claimRef},
		{"op": "replace", "path": "/spec/claimRef", "value": object{"apiVersion": "v1", "kind": "PersistentVolumeClaim",
			"namespace": claim.Namespace, "name": claim.Name, "uid": claim.UID}},
		{"op": "add", "path": "/spec/mountOptions", "value": []any{"ro", "noload"}},
	}, nil
}

func openBaoAuditOriginalComparisonPV(pv object, disk openBaoProviderDisk, temporaryClaim benchmarkResource) bool {
	ref := valueObject(pv, "spec", "claimRef")
	return recoveredNativeObject(pv, "v1", "PersistentVolume", "") && benchmarkIdentity(pv) == disk.PV &&
		providerRWOFilesystem(pv) && text(pv, "spec", "storageClassName") == "hcloud" &&
		text(pv, "spec", "persistentVolumeReclaimPolicy") == "Retain" && text(pv, "spec", "csi", "driver") == hetznerCSIDriver &&
		text(pv, "spec", "csi", "volumeHandle") == disk.ProviderHandle && text(pv, "spec", "csi", "fsType") == "ext4" &&
		providerVolumeBytes(text(pv, "spec", "capacity", "storage")) == disk.Bytes &&
		text(ref, "namespace") == temporaryClaim.Namespace && text(ref, "name") == temporaryClaim.Name && text(ref, "uid") == temporaryClaim.UID &&
		reflect.DeepEqual(value(pv, "spec", "mountOptions"), []any{"ro", "noload"})
}

func readOpenBaoAuditOriginalAttachment(ctx context.Context, c client, plan openBaoAuditReplayPlan, claimID benchmarkResource, node object) (benchmarkResource, error) {
	var zero benchmarkResource
	if c.readProviderVolume == nil || !stageResourceMatches(claimID, openBaoAuditOriginalClaim, text(plan.OriginalClaim, "metadata", "namespace")) {
		return zero, errOpenBaoAuditArchive
	}
	worker := text(node, "metadata", "name")
	claim, err := c.get(ctx, "persistentvolumeclaim", claimID.Namespace, claimID.Name, false)
	if err != nil || !openBaoAuditOriginalClaimMatches(claim, plan.OriginalClaim, claimID) || text(claim, "status", "phase") != "Bound" ||
		text(claim, "status", "capacity", "storage") != "40Gi" {
		return zero, errOpenBaoAuditArchive
	}
	disk := plan.Source.Original.Disk
	pv, err := c.get(ctx, "persistentvolume", "", disk.PV.Name, false)
	if err != nil || !openBaoAuditOriginalComparisonPV(pv, disk, claimID) || text(pv, "status", "phase") != "Bound" {
		return zero, errOpenBaoAuditArchive
	}
	attachments, err := c.list(ctx, "volumeattachments.storage.k8s.io", "")
	if err != nil || !recoveredStorageInventory(attachments, "storage.k8s.io/v1", "VolumeAttachment", "") {
		return zero, errOpenBaoAuditArchive
	}
	var attached benchmarkResource
	for _, candidate := range attachments {
		if text(candidate, "spec", "source", "persistentVolumeName") != disk.PV.Name {
			continue
		}
		if attached != zero || text(candidate, "spec", "attacher") != hetznerCSIDriver || text(candidate, "spec", "nodeName") != worker ||
			value(candidate, "status", "attached") != true {
			return zero, errOpenBaoAuditArchive
		}
		attached = benchmarkIdentity(candidate)
	}
	backend, err := c.readProviderVolume(ctx, disk.ProviderHandle)
	if err != nil || attached == zero || attached == disk.Attachment || !openBaoProviderVolumeMatches(backend, disk) ||
		!providerVolumeAttachedToNode(worker, backend, node) {
		return zero, errOpenBaoAuditArchive
	}
	return attached, nil
}

// The caller needs a fresh native detach receipt after the comparison Pod
// and its temporary PVC have been removed.
func openBaoAuditOriginalHandbackChanges(source openBaoAuditOriginal, pv object, scratch benchmarkResource) ([]object, error) {
	disk := source.Disk
	run, isolated := strings.CutPrefix(scratch.Namespace, openBaoAuditRestoreNamespacePrefix)
	temporaryRef := valueObject(pv, "spec", "claimRef")
	options := []any{"ro", "noload"}
	var originalClaimRef object
	if !isolated || !validCanonicalRunID(run) || !stageResourceMatches(scratch, openBaoAuditOriginalClaim, scratch.Namespace) ||
		json.Unmarshal([]byte(source.ClaimReference), &originalClaimRef) != nil ||
		!openBaoAuditOriginalComparisonPV(pv, disk, scratch) || text(pv, "status", "phase") != "Released" ||
		text(originalClaimRef, "namespace") != disk.PVC.Namespace || text(originalClaimRef, "name") != disk.PVC.Name ||
		text(originalClaimRef, "uid") != disk.PVC.UID {
		return nil, errOpenBaoAuditArchive
	}
	return []object{
		{"op": "test", "path": "/spec/persistentVolumeReclaimPolicy", "value": "Retain"},
		{"op": "test", "path": "/spec/claimRef", "value": temporaryRef},
		{"op": "test", "path": "/spec/mountOptions", "value": options},
		{"op": "replace", "path": "/spec/claimRef", "value": originalClaimRef},
		{"op": "remove", "path": "/spec/mountOptions"},
	}, nil
}
