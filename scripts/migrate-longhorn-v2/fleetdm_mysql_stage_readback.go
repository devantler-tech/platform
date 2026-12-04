package main

import (
	"context"
	"errors"
	"strings"
	"time"
)

func (c client) proveFleetDMStageProbe(ctx context.Context, r fleetDMStageRecord,
	disks []cnpgRecoveryDiskBinding) (pv, volume benchmarkResource, err error) {
	err = waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		pod, err := c.findFleetDMStageProbe(ctx, r)
		if err != nil {
			return errors.Join(errReadinessTerminal, err)
		}
		if pod == nil || text(pod, "status", "phase") != "Running" || text(pod, "spec", "nodeName") != r.Node ||
			!ready(valueObject(pod, "status")) {
			return errFleetDMStage
		}
		if err := c.verifyFleetDMStageConsumers(ctx, r, r.Probe); err != nil {
			return err
		}
		log, err := c.kubectl(ctx, nil, "logs", r.Probe.Name, "--namespace="+fleetDMNamespace, "--container=verify")
		if err != nil || strings.TrimSpace(string(log)) != "FLEETDM_V2_DESTINATION=READY" {
			return errors.Join(err, errFleetDMStage)
		}
		claim, err := c.get(ctx, "persistentvolumeclaim", fleetDMNamespace, r.Claim.Name, false)
		if err != nil || benchmarkIdentity(claim) != r.Claim || !matchesFleetDMStageClaim(claim, r.Run, r.Source) ||
			text(claim, "spec", "volumeName") != "pvc-"+r.Claim.UID {
			return errors.Join(err, errFleetDMStage)
		}
		pv, volume, err = readQualifiedV2Attachment(ctx, c, claim, r.Node, fleetDMNamespace, fleetDMMySQLSize,
			fleetDMStageBytes, disks, errFleetDMStage)
		return err
	})
	return
}

func (c client) verifyFleetDMStageConsumers(ctx context.Context, r fleetDMStageRecord, expected benchmarkResource) error {
	pods, err := c.list(ctx, "pods", fleetDMNamespace)
	if err != nil {
		return err
	}
	for _, pod := range pods {
		if podReferencesClaim(pod, r.Claim.Name) && benchmarkIdentity(pod) != expected {
			return errFleetDMStage
		}
	}
	return nil
}

func (c client) proveFleetDMStaged(ctx context.Context, r fleetDMStageRecord) error {
	if err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		return c.verifyFleetDMStageDetached(ctx, r)
	}); err != nil {
		return err
	}
	native, digest, err := bindFleetDMMySQLObservation(ctx, c, r.AttemptSource)
	if err != nil || digest != r.Confirmation || native.Node != r.Node {
		return errors.Join(err, errFleetDMStage)
	}
	return nil
}

func (c client) verifyFleetDMStageDetached(ctx context.Context, r fleetDMStageRecord) error {
	probe, err := c.get(ctx, "pod", fleetDMNamespace, r.Probe.Name, true)
	if err != nil || probe != nil {
		return errors.Join(err, errFleetDMStage)
	}
	if err := c.verifyFleetDMStageConsumers(ctx, r, benchmarkResource{}); err != nil {
		return err
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", fleetDMNamespace, r.Claim.Name, false)
	if err != nil || benchmarkIdentity(claim) != r.Claim || !matchesFleetDMStageClaim(claim, r.Run, r.Source) ||
		text(claim, "status", "phase") != "Bound" || text(claim, "spec", "volumeName") != r.PV.Name {
		return errors.Join(err, errFleetDMStage)
	}
	pv, err := c.get(ctx, "persistentvolume", "", r.PV.Name, false)
	if err != nil || !retainedPVBinding(pv, r.PV, r.Claim, fleetDMNamespace, "longhorn-v2", "driver.longhorn.io", r.Volume.Name) ||
		text(pv, "status", "phase") != "Bound" || text(pv, "spec", "capacity", "storage") != fleetDMMySQLSize {
		return errors.Join(err, errFleetDMStage)
	}
	if _, err := c.readFleetDMStageIdleBackend(ctx, r); err != nil {
		return err
	}
	attachments, err := c.list(ctx, "volumeattachments.storage.k8s.io", "")
	if err != nil {
		return err
	}
	for _, attachment := range attachments {
		if text(attachment, "spec", "source", "persistentVolumeName") == r.PV.Name ||
			text(attachment, "spec", "source", "inlineVolumeSpec", "csi", "volumeHandle") == r.Volume.Name {
			return errFleetDMStage
		}
	}
	return nil
}

func (c client) readFleetDMStageIdleBackend(ctx context.Context, r fleetDMStageRecord) (object, error) {
	backend, err := c.get(ctx, "volumes.longhorn.io", "longhorn-system", r.Volume.Name, false)
	if err != nil || !recoveredNativeObject(backend, "longhorn.io/v1beta2", "Volume", "longhorn-system") ||
		benchmarkIdentity(backend) != r.Volume || text(backend, "spec", "dataEngine") != "v2" ||
		text(backend, "spec", "size") != fleetDMStageBytes || verifyBenchmarkDetachedBackendState(backend) != nil {
		return nil, errors.Join(err, errFleetDMStage)
	}
	native, err := c.get(ctx, "volumeattachments.longhorn.io", "longhorn-system", r.Volume.Name, false)
	if err != nil || !recoveredNativeObject(native, "longhorn.io/v1beta2", "VolumeAttachment", "longhorn-system") ||
		!recoveredVolumeOwner(native, backend) || text(native, "spec", "volume") != r.Volume.Name ||
		!absentOrEmptyMap(value(native, "spec", "attachmentTickets")) ||
		!absentOrEmptyMap(value(native, "status", "attachmentTicketStatuses")) {
		return nil, errors.Join(err, errFleetDMStage)
	}
	return backend, nil
}
