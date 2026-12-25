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
	return c.verifyV2StageConsumers(ctx, fleetDMNamespace, r.Claim.Name, expected, errFleetDMStage)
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
	return c.verifyV2StageHasNoCSIAttachment(ctx, r.PV.Name, r.Volume.Name, errFleetDMStage)
}

func (c client) readFleetDMStageIdleBackend(ctx context.Context, r fleetDMStageRecord) (object, error) {
	return c.readIdleV2StageBackend(ctx, r.Volume, fleetDMStageBytes, errFleetDMStage)
}
