package main

import (
	"context"
	"errors"
	"strings"
	"time"
)

func (c client) proveRustFSStageProbe(ctx context.Context, record rustFSStageRecord,
	disks []cnpgRecoveryDiskBinding) (pv, volume benchmarkResource, err error) {
	err = waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		pod, err := c.readRustFSStageProbe(ctx, record)
		if errors.Is(err, errRustFSStage) {
			return errors.Join(errReadinessTerminal, err)
		}
		if err != nil {
			return err
		}
		if pod == nil || text(pod, "status", "phase") != "Running" || text(pod, "spec", "nodeName") != record.Node ||
			!ready(valueObject(pod, "status")) {
			return errRustFSStage
		}
		if err := c.verifyRustFSStageConsumers(ctx, record.Probe); err != nil {
			return err
		}
		log, err := c.kubectl(ctx, nil, "logs", record.Probe.Name, "--namespace="+rustFSNamespace, "--container=verify")
		if err != nil || strings.TrimSpace(string(log)) != "RUSTFS_V2_DESTINATION=READY" {
			return errors.Join(err, errRustFSStage)
		}
		claim, err := c.get(ctx, "persistentvolumeclaim", rustFSNamespace, rustFSTarget, false)
		if err != nil || benchmarkIdentity(claim) != record.Claim || !matchesRustFSStageClaim(claim, record) ||
			text(claim, "spec", "volumeName") != "pvc-"+record.Claim.UID {
			return errors.Join(err, errRustFSStage)
		}
		pv, volume, err = readQualifiedV2Attachment(ctx, c, claim, record.Node, rustFSNamespace,
			rustFSSize, rustFSBytes, disks, errRustFSStage)
		return err
	})
	return
}

func (c client) verifyRustFSStageDetached(ctx context.Context, record rustFSStageRecord) error {
	pod, err := c.get(ctx, "pod", rustFSNamespace, record.Probe.Name, true)
	if err != nil || pod != nil {
		return errors.Join(err, errRustFSStage)
	}
	if err := c.verifyRustFSStageConsumers(ctx, benchmarkResource{}); err != nil {
		return err
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", rustFSNamespace, rustFSTarget, false)
	if err != nil || !matchesRustFSStageClaim(claim, record) || benchmarkIdentity(claim) != record.Claim ||
		text(claim, "status", "phase") != "Bound" || text(claim, "spec", "volumeName") != record.PV.Name {
		return errors.Join(err, errRustFSStage)
	}
	pvs, err := c.list(ctx, "persistentvolumes", "")
	if err != nil {
		return err
	}
	pv, err := uniqueCSIVolumePV(pvs, record.PV, "driver.longhorn.io", record.Volume.Name, errRustFSStage)
	if err != nil || !retainedPVBinding(pv, record.PV, record.Claim, rustFSNamespace, "longhorn-v2", "driver.longhorn.io", record.Volume.Name) ||
		text(pv, "status", "phase") != "Bound" || text(pv, "spec", "capacity", "storage") != rustFSSize {
		return errors.Join(err, errRustFSStage)
	}
	if _, err := c.readIdleV2StageBackend(ctx, record.Volume, rustFSBytes, errRustFSStage); err != nil {
		return err
	}
	return c.verifyV2StageHasNoCSIAttachment(ctx, record.PV.Name, record.Volume.Name, errRustFSStage)
}
