package main

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

const releasedV1ArchiveAMD64Image = "ghcr.io/cloudnative-pg/postgresql@sha256:568fb1ed325658787eb49ab86c7ea23d81e7212046b496caa6ecec9f1c5bfa98"

func matchesReleasedV1ArchiveDestination(claim, desired object) bool {
	namespace := text(desired, "metadata", "namespace")
	return recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", namespace) &&
		text(claim, "metadata", "name") == releasedV1ArchiveDestination &&
		text(claim, "metadata", "annotations", releasedV1ArchiveOwner) == text(desired, "metadata", "annotations", releasedV1ArchiveOwner) &&
		text(claim, "metadata", "labels", "velero.io/exclude-from-backup") == "true" &&
		emptyArchiveList(value(claim, "metadata", "ownerReferences")) && providerRWOFilesystem(claim) &&
		text(claim, "spec", "storageClassName") == "longhorn-v2" &&
		text(claim, "spec", "resources", "requests", "storage") == text(desired, "spec", "resources", "requests", "storage") &&
		value(claim, "spec", "dataSource") == nil && value(claim, "spec", "dataSourceRef") == nil
}

func (c client) verifyReleasedV1ArchiveDetached(ctx context.Context, r releasedV1ArchiveRecord) error {
	a, err := r.assets()
	if err != nil {
		return err
	}
	return c.verifyDetachedV2Archive(ctx, a, r.Destination, r.PV, r.Volume, r.SourceVolume.Bytes)
}

func (c client) verifyDetachedV2Archive(ctx context.Context, a releasedV1ArchiveAssets,
	claimID, pvID, volumeID benchmarkResource, bytes int64,
) error {
	claim, err := c.get(ctx, "persistentvolumeclaim", a.scope(), releasedV1ArchiveDestination, false)
	if err != nil || benchmarkIdentity(claim) != claimID || !matchesReleasedV1ArchiveDestination(claim, a.destination()) ||
		text(claim, "status", "phase") != "Bound" || text(claim, "spec", "volumeName") != pvID.Name {
		return errors.Join(err, errReleasedV1Archive)
	}
	pv, err := c.get(ctx, "persistentvolume", "", pvID.Name, false)
	if err != nil || !recoveredNativeObject(pv, "v1", "PersistentVolume", "") || benchmarkIdentity(pv) != pvID ||
		text(pv, "status", "phase") != "Bound" || text(pv, "spec", "persistentVolumeReclaimPolicy") != "Retain" ||
		text(pv, "spec", "storageClassName") != "longhorn-v2" || text(pv, "spec", "capacity", "storage") != a.capacity ||
		text(pv, "spec", "claimRef", "uid") != claimID.UID || text(pv, "spec", "claimRef", "namespace") != a.scope() ||
		text(pv, "spec", "claimRef", "name") != releasedV1ArchiveDestination ||
		text(pv, "spec", "csi", "driver") != "driver.longhorn.io" || text(pv, "spec", "csi", "volumeHandle") != volumeID.Name {
		return errors.Join(err, errReleasedV1Archive)
	}
	return c.verifyDetachedV2ArchiveBackend(ctx, pvID, volumeID, bytes)
}

func (c client) verifyDetachedV2ArchiveBackend(ctx context.Context, pvID, volumeID benchmarkResource, bytes int64) error {
	b, err := c.readReleasedArchiveBackend(ctx, volumeID.Name)
	if err != nil || !recoveredNativeObject(b.volume, "longhorn.io/v1beta2", "Volume", "longhorn-system") ||
		benchmarkIdentity(b.volume) != volumeID || text(b.volume, "spec", "dataEngine") != "v2" ||
		text(b.volume, "spec", "size") != strconv.FormatInt(bytes, 10) || verifyBenchmarkDetachedBackendState(b.volume) != nil ||
		!recoveredNativeObject(b.tickets, "longhorn.io/v1beta2", "VolumeAttachment", "longhorn-system") ||
		text(b.tickets, "metadata", "name") != volumeID.Name || text(b.tickets, "spec", "volume") != volumeID.Name ||
		!emptyDetachedV1Tickets(value(b.tickets, "spec", "attachmentTickets")) ||
		!emptyDetachedV1Tickets(value(b.tickets, "status", "attachmentTicketStatuses")) ||
		!recoveredStorageInventory(b.attachments, "storage.k8s.io/v1", "VolumeAttachment", "") ||
		slices.ContainsFunc(b.attachments, func(attachment object) bool {
			return text(attachment, "spec", "source", "persistentVolumeName") == pvID.Name ||
				text(attachment, "spec", "source", "inlineVolumeSpec", "csi", "volumeHandle") == volumeID.Name
		}) {
		return errors.Join(err, errReleasedV1Archive)
	}
	return nil
}

func matchesReleasedV1ArchivePod(pod, expected object, uid, node string) bool {
	namespace := text(expected, "metadata", "namespace")
	if !recoveredNativeObject(pod, "v1", "Pod", namespace) || text(pod, "metadata", "uid") != uid ||
		text(pod, "spec", "nodeName") != node || !matchStorageCopyVolumePodShape(pod, expected, namespace, releasedV1ArchiveOwner) ||
		!reflect.DeepEqual(value(pod, "spec", "nodeSelector"), value(expected, "spec", "nodeSelector")) {
		return false
	}
	states, _ := value(pod, "status", "containerStatuses").([]any)
	if len(states) != 1 {
		return false
	}
	state, _ := states[0].(object)
	image := strings.TrimPrefix(text(state, "imageID"), "docker-pullable://")
	return text(state, "name") == "archive" && value(state, "restartCount") == float64(0) &&
		(image == releasedV1ArchiveImage || image == releasedV1ArchiveAMD64Image)
}

func (c client) readReleasedV1ArchivePod(ctx context.Context, desired object, owner benchmarkResource, node string) (object, error) {
	pod, err := c.get(ctx, "pod", owner.Namespace, owner.Name, false)
	if err != nil {
		return nil, err
	}
	expected, err := c.expectedCopyPodTopology(ctx, pod, desired, node)
	if err != nil || !matchesReleasedV1ArchivePod(pod, expected, owner.UID, node) {
		return nil, errors.Join(err, errReleasedV1Archive)
	}
	return pod, nil
}

func (c client) readReleasedV1ArchiveStaging(ctx context.Context, r releasedV1ArchiveRecord, claimID, probeID benchmarkResource,
	disks []cnpgRecoveryDiskBinding) (benchmarkResource, benchmarkResource, error) {
	var zero benchmarkResource
	a, err := r.assets()
	if err != nil {
		return zero, zero, err
	}
	pod, err := c.readReleasedV1ArchivePod(ctx, a.initializePod(), probeID, a.node)
	if err != nil || text(pod, "status", "phase") != "Running" || !ready(valueObject(pod, "status")) {
		return zero, zero, errors.Join(err, errReleasedV1Archive)
	}
	logs, err := c.kubectl(ctx, nil, "logs", probeID.Name, "--namespace="+a.scope(), "--container=archive")
	if err != nil || strings.TrimSpace(string(logs)) != "RELEASED_V1_ARCHIVE_DESTINATION=READY" {
		return zero, zero, errors.Join(err, errReleasedV1Archive)
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", a.scope(), releasedV1ArchiveDestination, false)
	if err != nil || benchmarkIdentity(claim) != claimID || !matchesReleasedV1ArchiveDestination(claim, a.destination()) {
		return zero, zero, errors.Join(err, errReleasedV1Archive)
	}
	return readQualifiedV2Attachment(ctx, c, claim, a.node, a.scope(), a.capacity,
		strconv.FormatInt(r.SourceVolume.Bytes, 10), disks, errReleasedV1Archive)
}
