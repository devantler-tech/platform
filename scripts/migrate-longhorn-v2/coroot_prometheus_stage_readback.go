package main

import (
	"context"
	"errors"
	"strings"
	"time"
)

func (c client) verifyCorootPrometheusStageConsumers(ctx context.Context, r corootPrometheusStageRecord, expected benchmarkResource) error {
	pods, err := c.list(ctx, "pods", corootPrometheusNamespace)
	if err != nil {
		return err
	}
	found := false
	for _, pod := range pods {
		if !podReferencesClaim(pod, r.Claim.Name) {
			continue
		}
		if found || benchmarkIdentity(pod) != expected {
			return errCorootPrometheusStage
		}
		found = true
	}
	if found != (expected.UID != "") {
		return errCorootPrometheusStage
	}
	return nil
}

func (c client) verifyCorootPrometheusStageAttachment(ctx context.Context, r corootPrometheusStageRecord,
	disks []cnpgRecoveryDiskBinding) (pv, volume benchmarkResource, err error) {
	err = waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		pod, err := c.findCorootPrometheusStageProbe(ctx, r)
		if err != nil {
			return errors.Join(errReadinessTerminal, err)
		}
		if pod == nil || text(pod, "status", "phase") != "Running" || text(pod, "spec", "nodeName") != r.Node ||
			!ready(valueObject(pod, "status")) {
			return errCorootPrometheusStage
		}
		if err := c.verifyCorootPrometheusStageConsumers(ctx, r, r.Probe); err != nil {
			return err
		}
		log, err := c.kubectl(ctx, nil, "logs", r.Probe.Name, "--namespace="+corootPrometheusNamespace, "--container=verify")
		if err != nil || strings.TrimSpace(string(log)) != "PROMETHEUS_V2_DESTINATION=READY" {
			return errors.Join(err, errCorootPrometheusStage)
		}
		claim, err := c.get(ctx, "persistentvolumeclaim", corootPrometheusNamespace, r.Claim.Name, false)
		if err != nil || benchmarkIdentity(claim) != r.Claim || !matchesCorootPrometheusStageClaim(claim, r.Run, r.Source) ||
			text(claim, "spec", "volumeName") != "pvc-"+r.Claim.UID {
			return errors.Join(err, errCorootPrometheusStage)
		}
		pv, volume, err = readQualifiedV2Attachment(ctx, c, claim, r.Node, corootPrometheusNamespace, corootPrometheusStageSize,
			corootPrometheusStageBytes, disks, errCorootPrometheusStage)
		return err
	})
	return
}

func (c client) verifyCorootPrometheusStageDetached(ctx context.Context, r corootPrometheusStageRecord) error {
	probe, err := c.get(ctx, "pod", corootPrometheusNamespace, r.Probe.Name, true)
	if err != nil || probe != nil {
		return errors.Join(err, errCorootPrometheusStage)
	}
	if err := c.verifyCorootPrometheusStageConsumers(ctx, r, benchmarkResource{}); err != nil {
		return err
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", corootPrometheusNamespace, r.Claim.Name, false)
	if err != nil || benchmarkIdentity(claim) != r.Claim || !matchesCorootPrometheusStageClaim(claim, r.Run, r.Source) ||
		text(claim, "status", "phase") != "Bound" || text(claim, "spec", "volumeName") != r.PV.Name {
		return errors.Join(err, errCorootPrometheusStage)
	}
	pv, err := c.get(ctx, "persistentvolume", "", r.PV.Name, false)
	if err != nil || !retainedPVBinding(pv, r.PV, r.Claim, corootPrometheusNamespace, "longhorn-v2", "driver.longhorn.io", r.Volume.Name) ||
		text(pv, "status", "phase") != "Bound" || text(pv, "spec", "capacity", "storage") != corootPrometheusStageSize {
		return errors.Join(err, errCorootPrometheusStage)
	}
	volume, err := c.get(ctx, "volumes.longhorn.io", "longhorn-system", r.Volume.Name, false)
	if err != nil || !recoveredNativeObject(volume, "longhorn.io/v1beta2", "Volume", "longhorn-system") ||
		benchmarkIdentity(volume) != r.Volume || text(volume, "spec", "dataEngine") != "v2" ||
		text(volume, "spec", "size") != corootPrometheusStageBytes || verifyBenchmarkDetachedBackendState(volume) != nil {
		return errors.Join(err, errCorootPrometheusStage)
	}
	native, err := c.get(ctx, "volumeattachments.longhorn.io", "longhorn-system", r.Volume.Name, false)
	if err != nil || !recoveredNativeObject(native, "longhorn.io/v1beta2", "VolumeAttachment", "longhorn-system") ||
		!recoveredVolumeOwner(native, volume) || text(native, "spec", "volume") != r.Volume.Name ||
		!absentOrEmptyMap(value(native, "spec", "attachmentTickets")) || !absentOrEmptyMap(value(native, "status", "attachmentTicketStatuses")) {
		return errors.Join(err, errCorootPrometheusStage)
	}
	attachments, err := c.list(ctx, "volumeattachments.storage.k8s.io", "")
	if err != nil {
		return err
	}
	for _, attachment := range attachments {
		if text(attachment, "spec", "source", "persistentVolumeName") == r.PV.Name ||
			text(attachment, "spec", "source", "inlineVolumeSpec", "csi", "volumeHandle") == r.Volume.Name {
			return errCorootPrometheusStage
		}
	}
	return nil
}
