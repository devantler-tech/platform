package main

import (
	"context"
	"errors"
	"strconv"
)

type fleetDMRebindStorage struct {
	helm, controller, original, staged, backend object
}

type fleetDMRetainedClaim struct {
	identity, pv          benchmarkResource
	class, driver, handle string
}

func fleetDMRetainedClaims(record fleetDMCutoverRecord) (original, stage fleetDMRetainedClaim) {
	from, to := record.Witness.Original.Volume, record.Witness.Stage
	return fleetDMRetainedClaim{
		identity: benchmarkResource{Name: from.Claim, UID: from.ClaimUID, Namespace: fleetDMNamespace},
		pv:       benchmarkResource{Name: from.PV, UID: from.PVUID},
		class:    "hcloud", driver: hetznerCSIDriver, handle: from.Handle,
	}, fleetDMRetainedClaim{
		identity: to.Claim, pv: to.PV, class: "longhorn-v2", driver: "driver.longhorn.io", handle: to.Volume.Name,
	}
}

func (r fleetDMRetainedClaim) matchesPV(pv object) bool {
	return retainedPVBinding(pv, r.pv, r.identity, fleetDMNamespace, r.class, r.driver, r.handle) &&
		text(pv, "spec", "capacity", "storage") == fleetDMMySQLSize
}

func (r fleetDMRetainedClaim) matchesBoundClaim(claim, pv object) bool {
	return r.matchesPV(pv) && text(pv, "status", "phase") == "Bound" &&
		recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", fleetDMNamespace) &&
		benchmarkIdentity(claim) == r.identity && providerRWOFilesystem(claim) &&
		text(claim, "spec", "storageClassName") == r.class && text(claim, "spec", "volumeName") == r.pv.Name &&
		text(claim, "spec", "resources", "requests", "storage") == fleetDMMySQLSize && text(claim, "status", "phase") == "Bound"
}

func (r fleetDMRetainedClaim) matchesDetachedProvider(disk object) bool {
	assignee, known := disk["assignee"]
	return known && assignee == nil && disk["server"] == nil && r.matchesProviderIdentity(disk)
}

func (r fleetDMRetainedClaim) matchesProviderIdentity(disk object) bool {
	id, err := strconv.ParseInt(r.handle, 10, 64)
	return err == nil && id > 0 && id < 1<<53 && strconv.FormatInt(id, 10) == r.handle &&
		disk["id"] == float64(id) && disk["size"] == float64(20) && disk["status"] == "available" &&
		text(disk, "linux_device") == "/dev/disk/by-id/scsi-0HC_Volume_"+r.handle &&
		text(disk, "labels", "managed-by") == "csi-driver" && text(disk, "labels", "pv-name") == r.pv.Name &&
		text(disk, "labels", "pvc-name") == r.identity.Name && text(disk, "labels", "pvc-namespace") == fleetDMNamespace
}

func (c client) verifyFleetDMOriginalProviderSource(ctx context.Context, record fleetDMCutoverRecord) error {
	if !record.valid() {
		return errFleetDMClaimRebind
	}
	source, _ := fleetDMRetainedClaims(record)
	return c.verifyFleetDMProviderAssignment(ctx, source, record.Witness.Original.Node)
}

func (c client) verifyFleetDMProviderAssignment(ctx context.Context, source fleetDMRetainedClaim, name string) error {
	if c.readProviderVolume == nil {
		return errFleetDMClaimRebind
	}
	node, err := c.get(ctx, "node", "", name, false)
	server, known := openBaoServerID(node)
	if err != nil || !known || !recoveredNativeObject(node, "v1", "Node", "") || !ready(valueObject(node, "status")) {
		return errors.Join(err, errFleetDMClaimRebind)
	}
	disk, err := c.readProviderVolume(ctx, source.handle)
	if err != nil || !source.matchesProviderIdentity(disk) || text(disk, "assignee", "type") != "server" ||
		value(disk, "assignee", "id") != float64(server) || disk["server"] != nil && disk["server"] != float64(server) {
		return errors.Join(err, errFleetDMClaimRebind)
	}
	return nil
}

func (r fleetDMRetainedClaim) uniquePV(pvs []object) (object, error) {
	return uniqueCSIVolumePV(pvs, r.pv, r.driver, r.handle, errFleetDMClaimRebind)
}

func uniqueCSIVolumePV(pvs []object, expected benchmarkResource, driver, handle string, refused error) (object, error) {
	var observed object
	for _, pv := range pvs {
		sameName := text(pv, "metadata", "name") == expected.Name
		sameDisk := text(pv, "spec", "csi", "driver") == driver && text(pv, "spec", "csi", "volumeHandle") == handle
		if !sameName && !sameDisk {
			continue
		}
		if observed != nil || !sameName || !sameDisk || benchmarkIdentity(pv) != expected {
			return nil, refused
		}
		observed = pv
	}
	if observed == nil {
		return nil, refused
	}
	return observed, nil
}

func (c client) readFleetDMRebindStorage(ctx context.Context, record fleetDMCutoverRecord) (fleetDMRebindStorage, error) {
	var storage fleetDMRebindStorage
	if c.context != "admin@prod" || c.readProviderVolume == nil || !record.valid() {
		return storage, errFleetDMClaimRebind
	}
	original, stage := fleetDMRetainedClaims(record)
	source := record.Witness.Original
	var err error
	storage.helm, err = c.get(ctx, "helmrelease", fleetDMNamespace, fleetDMNamespace, false)
	if err != nil || !fleetDMOwnedPause(storage.helm, source.HelmRelease, record.Run, record.Source) {
		return storage, errors.Join(err, errFleetDMClaimRebind)
	}
	storage.controller, err = c.get(ctx, "statefulset", fleetDMNamespace, fleetDMMySQLController, false)
	plan := fleetDMClaimRebind{Source: source, Stage: record.Witness.Stage}
	if err != nil || !plan.controllerStopped(storage.helm, storage.controller) {
		return storage, errors.Join(err, errFleetDMClaimRebind)
	}
	pvs, err := c.list(ctx, "persistentvolumes", "")
	if err != nil {
		return storage, err
	}
	storage.original, err = original.uniquePV(pvs)
	if err != nil || !original.matchesPV(storage.original) {
		return storage, errors.Join(err, errFleetDMClaimRebind)
	}
	storage.staged, err = stage.uniquePV(pvs)
	if err != nil || text(storage.staged, "spec", "persistentVolumeReclaimPolicy") != "Retain" {
		return storage, errors.Join(err, errFleetDMClaimRebind)
	}
	disk, err := c.readProviderVolume(ctx, original.handle)
	if err != nil || !original.matchesDetachedProvider(disk) {
		return storage, errors.Join(err, errFleetDMClaimRebind)
	}
	if err := c.verifyFleetDMRebindConsumers(ctx, original, stage); err != nil {
		return storage, err
	}
	storage.backend, err = c.readFleetDMStageIdleBackend(ctx, record.Witness.Stage)
	return storage, err
}

func (c client) verifyFleetDMRebindConsumers(ctx context.Context, original, stage fleetDMRetainedClaim) error {
	pods, err := c.list(ctx, "pods", fleetDMNamespace)
	if err != nil {
		return err
	}
	for _, pod := range pods {
		if text(pod, "metadata", "name") == fleetDMMySQLPod ||
			podReferencesClaim(pod, original.identity.Name) || podReferencesClaim(pod, stage.identity.Name) {
			return errFleetDMClaimRebind
		}
	}
	attachments, err := c.list(ctx, "volumeattachments.storage.k8s.io", "")
	if err != nil {
		return err
	}
	for _, attachment := range attachments {
		pv := text(attachment, "spec", "source", "persistentVolumeName")
		handle := text(attachment, "spec", "source", "inlineVolumeSpec", "csi", "volumeHandle")
		if pv == original.pv.Name || pv == stage.pv.Name || handle == original.handle || handle == stage.handle {
			return errFleetDMClaimRebind
		}
	}
	return nil
}
