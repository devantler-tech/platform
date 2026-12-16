package main

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"strings"
)

const (
	releasedV1ArchiveClaim = "original-v1"
	releasedV1ArchiveOwner = "storage.platform.devantler.tech/released-v1-archive"
)

var errReleasedV1Archive = errors.New("historical V1 filesystem or temporary binding is unverified")

// releasedV1Archive holds the identities and full original claimRef to
// persist before the source PV is temporarily rebound.
type releasedV1Archive struct {
	PVName, PVUID, VolumeUID, TicketUID string
	Class, Capacity                     string
	Bytes                               int64
	OriginalRef                         object
}

func (c client) readReleasedV1ArchiveSource(ctx context.Context, pvName, confirmation string) (releasedV1Archive, object, error) {
	current, err := c.readDetachedV1SourceObjects(ctx, pvName)
	if err != nil {
		return releasedV1Archive{}, nil, err
	}
	archive, err := newReleasedV1Archive(current.pv, current.claim, current.volume, current.tickets, current.attachments, confirmation)
	if err != nil {
		return releasedV1Archive{}, nil, errReleasedV1Archive
	}
	return archive, current.pv, nil
}

func newReleasedV1Archive(pv, currentClaim, volume, tickets object, attachments []object, confirmation string) (releasedV1Archive, error) {
	s, err := bindDetachedV1Source(pv, currentClaim, volume, tickets, nil, attachments)
	if err != nil || s.Phase != "Released" || s.Digest != confirmation {
		return releasedV1Archive{}, errReleasedV1Archive
	}
	archive := releasedV1Archive{
		PVName: text(pv, "metadata", "name"), PVUID: text(pv, "metadata", "uid"),
		VolumeUID: text(volume, "metadata", "uid"), TicketUID: text(tickets, "metadata", "uid"),
		Class: text(pv, "spec", "storageClassName"), Capacity: text(pv, "spec", "capacity", "storage"),
		Bytes: s.Bytes, OriginalRef: maps.Clone(valueObject(pv, "spec", "claimRef")),
	}
	if !archive.releasedPV(pv) || !archive.idleSource(volume, tickets, attachments) {
		return releasedV1Archive{}, errReleasedV1Archive
	}
	return archive, nil
}

func (a releasedV1Archive) validSourceIdentity() bool {
	claimUID := text(a.OriginalRef, "uid")
	return a.PVName == "pvc-"+claimUID && isolationUID.MatchString(claimUID) &&
		isolationUID.MatchString(a.PVUID) && isolationUID.MatchString(a.VolumeUID) && isolationUID.MatchString(a.TicketUID) &&
		text(a.OriginalRef, "apiVersion") == "v1" && text(a.OriginalRef, "kind") == "PersistentVolumeClaim" &&
		a.Class == "longhorn-wffc"
}

func (a releasedV1Archive) weddingSource() bool {
	return a.validSourceIdentity() && text(a.OriginalRef, "namespace") == "wedding-app" &&
		text(a.OriginalRef, "name") == "wedding-db-1" && a.Capacity == "2Gi" && a.Bytes == int64(2*recoveryGiB)
}

func (a releasedV1Archive) databaseSource() bool {
	if !a.validSourceIdentity() {
		return false
	}
	switch text(a.OriginalRef, "namespace") + "/" + text(a.OriginalRef, "name") {
	case "wedding-app/wedding-db-2", "wedding-app/wedding-db-3", "business-site-dev/portal-preview-db-1":
		return a.Capacity == "2Gi" && a.Bytes == int64(2*recoveryGiB)
	case "umami/umami-db-1":
		return a.Capacity == "5Gi" && a.Bytes == int64(5*recoveryGiB)
	case "observability/coroot-db-1", "observability/coroot-db-2", "observability/coroot-db-8":
		return a.Capacity == "10Gi" && a.Bytes == int64(10*recoveryGiB)
	default:
		return false
	}
}

func (a releasedV1Archive) releasedPV(pv object) bool {
	return text(pv, "status", "phase") == "Released" && a.matchesPV(pv)
}

func (a releasedV1Archive) matchesPV(pv object) bool {
	if !recoveredNativeObject(pv, "v1", "PersistentVolume", "") ||
		text(pv, "metadata", "name") != a.PVName || text(pv, "metadata", "uid") != a.PVUID ||
		text(pv, "spec", "persistentVolumeReclaimPolicy") != "Retain" ||
		text(pv, "spec", "storageClassName") != a.Class || text(pv, "spec", "capacity", "storage") != a.Capacity ||
		text(pv, "spec", "volumeMode") != "Filesystem" || text(pv, "spec", "csi", "fsType") != "ext4" ||
		text(pv, "spec", "csi", "volumeHandle") != a.PVName || text(pv, "spec", "csi", "driver") != "driver.longhorn.io" ||
		value(pv, "spec", "volumeAttributesClassName") != nil ||
		!reflect.DeepEqual(value(pv, "spec", "accessModes"), []any{"ReadWriteOnce"}) ||
		!emptyArchiveList(value(pv, "spec", "mountOptions")) || !emptyArchiveList(value(pv, "metadata", "ownerReferences")) {
		return false
	}
	for key := range valueObject(pv, "spec", "csi") {
		if strings.HasSuffix(key, "SecretRef") {
			return false
		}
	}
	return true
}

func (a releasedV1Archive) matchesArchiveClaim(claim object, namespace, owner string) bool {
	desired, err := a.claim(namespace, owner)
	return err == nil && recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", namespace) &&
		text(claim, "metadata", "name") == releasedV1ArchiveClaim &&
		text(claim, "metadata", "uid") != text(a.OriginalRef, "uid") &&
		text(claim, "metadata", "annotations", releasedV1ArchiveOwner) == owner &&
		text(claim, "metadata", "labels", "velero.io/exclude-from-backup") == "true" &&
		emptyArchiveList(value(claim, "metadata", "ownerReferences")) && reflect.DeepEqual(value(claim, "spec"), value(desired, "spec"))
}

func (a releasedV1Archive) idleSource(volume, tickets object, attachments []object) bool {
	bytes, exact := v1VolumeBytes(text(volume, "spec", "size"))
	return text(volume, "metadata", "uid") == a.VolumeUID &&
		text(tickets, "metadata", "uid") == a.TicketUID &&
		exact && a.Bytes == bytes && value(volume, "spec", "encrypted") == false &&
		text(volume, "spec", "accessMode") == "rwo" &&
		idleDetachedV1Backend(volume, tickets, attachments, a.PVName)
}

func emptyArchiveList(raw any) bool {
	items, list := raw.([]any)
	return raw == nil || list && len(items) == 0
}

func releasedV1ArchiveScope(namespace, owner string) bool {
	run, source, ok := strings.Cut(owner, ":")
	return ok && validBenchmarkOwner(run, source) && namespace == "longhorn-archive-"+run
}

func (a releasedV1Archive) claim(namespace, owner string) (object, error) {
	if !releasedV1ArchiveScope(namespace, owner) {
		return nil, errReleasedV1Archive
	}
	return object{
		"apiVersion": "v1", "kind": "PersistentVolumeClaim",
		"metadata": object{
			"name": releasedV1ArchiveClaim, "namespace": namespace,
			"labels":      object{"velero.io/exclude-from-backup": "true"},
			"annotations": object{releasedV1ArchiveOwner: owner},
		},
		"spec": object{
			"accessModes": []any{"ReadWriteOnce"}, "volumeMode": "Filesystem", "volumeName": a.PVName,
			"storageClassName": a.Class, "resources": object{"requests": object{"storage": a.Capacity}},
		},
	}, nil
}

func (a releasedV1Archive) bindChanges(pv, claim object, namespace, owner string) ([]object, error) {
	if !a.releasedPV(pv) || !reflect.DeepEqual(value(pv, "spec", "claimRef"), a.OriginalRef) ||
		!a.matchesArchiveClaim(claim, namespace, owner) || text(claim, "status", "phase") != "Pending" {
		return nil, errReleasedV1Archive
	}
	ref := object{
		"apiVersion": "v1", "kind": "PersistentVolumeClaim", "namespace": namespace, "name": releasedV1ArchiveClaim,
		"uid": text(claim, "metadata", "uid"), "resourceVersion": text(claim, "metadata", "resourceVersion"),
	}
	return archiveClaimRefChanges(a.OriginalRef, ref), nil
}

func (a releasedV1Archive) matchesBoundArchiveClaim(pv, claim object, namespace, owner, uid string) bool {
	ref := valueObject(pv, "spec", "claimRef")
	return a.matchesPV(pv) && text(pv, "status", "phase") == "Bound" &&
		a.matchesArchiveClaim(claim, namespace, owner) && text(claim, "status", "phase") == "Bound" &&
		text(claim, "metadata", "uid") == uid && text(ref, "uid") == uid && text(ref, "namespace") == namespace &&
		text(ref, "name") == releasedV1ArchiveClaim && text(ref, "apiVersion") == "v1" && text(ref, "kind") == "PersistentVolumeClaim"
}

func (a releasedV1Archive) restoreChanges(pv, temporaryClaim, volume, tickets object, attachments []object, namespace, owner, claimUID string) ([]object, error) {
	ref := valueObject(pv, "spec", "claimRef")
	if temporaryClaim != nil || !a.releasedPV(pv) || !a.idleSource(volume, tickets, attachments) ||
		!releasedV1ArchiveScope(namespace, owner) || !isolationUID.MatchString(claimUID) ||
		text(ref, "apiVersion") != "v1" || text(ref, "kind") != "PersistentVolumeClaim" ||
		text(ref, "namespace") != namespace || text(ref, "name") != releasedV1ArchiveClaim ||
		text(ref, "uid") != claimUID || claimUID == text(a.OriginalRef, "uid") {
		return nil, errReleasedV1Archive
	}
	return archiveClaimRefChanges(ref, a.OriginalRef), nil
}

func archiveClaimRefChanges(before, after object) []object {
	return []object{
		{"op": "test", "path": "/spec/claimRef", "value": before},
		{"op": "test", "path": "/spec/persistentVolumeReclaimPolicy", "value": "Retain"},
		{"op": "test", "path": "/status/phase", "value": "Released"},
		{"op": "replace", "path": "/spec/claimRef", "value": after},
	}
}
