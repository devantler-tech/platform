package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	fleetDMCopyWaiting  = "FLEETDM_MYSQL_OFFLINE_COPY=WAITING_FOR_ISOLATION"
	fleetDMCopyVerified = "FLEETDM_MYSQL_OFFLINE_COPY=VERIFIED contents=IDENTICAL"
)

func (c client) openFleetDMCopyGate(ctx context.Context, cm object) error {
	record, err := readFleetDMCutoverRecord(cm)
	if err != nil || c.context != "admin@prod" || record.Copy.nextAsset() != "" ||
		(record.Phase != "copy-requested" && record.Phase != "copy-release-requested") {
		return errors.Join(err, errFleetDMCutoverJournal)
	}
	gate, policy, err := c.readFleetDMCopyControl(ctx, record)
	if err != nil {
		return err
	}
	released := record.Run + ":" + record.Source
	if record.Phase == "copy-release-requested" && text(gate, "data", "state") == released {
		return nil
	}
	if text(gate, "data", "state") != "hold" {
		return errFleetDMCutoverJournal
	}
	created, err := c.get(ctx, "pod", fleetDMNamespace, record.Copy.Pod.Name, false)
	if err != nil || benchmarkIdentity(created) != record.Copy.Pod {
		return errors.Join(err, errFleetDMCopyQuiescence)
	}
	activation := temporaryV2Activation{c: c, source: record.AttemptSource, owner: record.AttemptRun, pools: c.inventoryPools}
	storage, err := activation.observeRecoveryStorage(ctx, nil)
	if err != nil {
		return err
	}
	var network recoveryCiliumDatapath
	if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		_, proof, err := proveFleetDMCopyMounts(ctx, c, record, created, policy, storage.Disks)
		if err != nil {
			return err
		}
		log, err := c.kubectl(ctx, nil, "logs", record.Copy.Pod.Name, "--namespace="+fleetDMNamespace, "--container=copy", "--tail=10")
		if err != nil || strings.TrimSpace(string(log)) != fleetDMCopyWaiting {
			return errors.Join(err, errFleetDMCopyQuiescence)
		}
		network = proof
		return nil
	}); err != nil {
		return err
	}
	roster, err := observeBenchmarkAPIServers(ctx, c)
	if err != nil {
		return err
	}
	epoch, err := c.readAndProveFleetDMCopyFence(ctx, record, roster)
	if err != nil {
		return err
	}
	if record.Phase == "copy-requested" {
		record.Phase = "copy-release-requested"
		if err := c.advanceFleetDMCutover(ctx, cm, record); err != nil {
			return err
		}
	}
	_, current, err := proveFleetDMCopyMounts(ctx, c, record, created, policy, storage.Disks)
	if err != nil || !sameStorageCopyIsolation(network, current) {
		return errors.Join(err, errFleetDMCopyQuiescence)
	}
	fence, err := c.readAndProveFleetDMCopyFence(ctx, record, roster)
	if err != nil || fence != epoch {
		return errors.Join(err, errFleetDMCopyQuiescence)
	}
	if err := sourceCurrent(ctx, c.run, record.AttemptSource); err != nil {
		return err
	}
	writeErr := c.patch(ctx, "configmap", fleetDMNamespace, gate,
		object{"op": "test", "path": "/data/state", "value": "hold"},
		object{"op": "replace", "path": "/data/state", "value": released})
	observed, _, err := c.readFleetDMCopyControl(ctx, record)
	if err != nil || text(observed, "data", "state") != released {
		return errors.Join(err, writeErr, errFleetDMCutoverJournal)
	}
	return nil
}

func (c client) verifyFleetDMCopy(ctx context.Context, cm object) error {
	record, err := readFleetDMCutoverRecord(cm)
	if err != nil || record.Phase != "copy-release-requested" || c.context != "admin@prod" {
		return errors.Join(err, errFleetDMCutoverJournal)
	}
	gate, policy, err := c.readFleetDMCopyControl(ctx, record)
	if err != nil || text(gate, "data", "state") != record.Run+":"+record.Source {
		return errors.Join(err, errFleetDMCutoverJournal)
	}
	created, err := c.get(ctx, "pod", fleetDMNamespace, record.Copy.Pod.Name, false)
	if err != nil || benchmarkIdentity(created) != record.Copy.Pod {
		return errors.Join(err, errFleetDMCopyQuiescence)
	}
	activation := temporaryV2Activation{c: c, source: record.AttemptSource, owner: record.AttemptRun, pools: c.inventoryPools}
	storage, err := activation.observeRecoveryStorage(ctx, nil)
	if err != nil {
		return err
	}
	if err := waitReadyWithin(ctx, 12*time.Minute, func(ctx context.Context) error {
		pod, _, err := proveFleetDMCopyMounts(ctx, c, record, created, policy, storage.Disks)
		if err != nil {
			return err
		}
		log, err := c.kubectl(ctx, nil, "logs", record.Copy.Pod.Name, "--namespace="+fleetDMNamespace, "--container=copy", "--tail=10")
		if err != nil || !fleetDMVerifiedCopyResult(pod, log) {
			return errors.Join(err, errFleetDMCopyQuiescence)
		}
		return nil
	}); err != nil {
		return err
	}
	if _, err := c.readAndProveFleetDMCopyFence(ctx, record, nil); err != nil {
		return err
	}
	record.Phase = "copy-verified"
	return c.advanceFleetDMCutover(ctx, cm, record)
}

func fleetDMVerifiedCopyResult(pod object, log []byte) bool {
	statuses, _ := value(pod, "status", "initContainerStatuses").([]any)
	if len(statuses) != 1 {
		return false
	}
	status, _ := statuses[0].(object)
	return text(status, "name") == "copy" && text(status, "imageID") == fleetDMMySQLImage &&
		text(status, "state", "terminated", "reason") == "Completed" && value(status, "state", "terminated", "exitCode") == float64(0) &&
		strings.TrimSpace(string(log)) == fleetDMCopyWaiting+"\n"+fleetDMCopyVerified
}

func (c client) checkFleetDMCopyTerminal(ctx context.Context, record fleetDMCutoverRecord, pod object) error {
	if c.context != "admin@prod" || record.Copy.Pod == (benchmarkResource{}) || benchmarkIdentity(pod) != record.Copy.Pod ||
		text(pod, "metadata", "annotations", fleetDMCopyOwner) != record.Run+":"+record.Source {
		return errFleetDMCopyQuiescence
	}
	if text(pod, "status", "phase") != "Failed" {
		return nil
	}
	log, err := c.kubectl(ctx, nil, "logs", record.Copy.Pod.Name, "--namespace="+fleetDMNamespace, "--container=copy", "--tail=1")
	if err == nil {
		phase, _ := strings.CutPrefix(strings.TrimSpace(string(log)), "FLEETDM_MYSQL_OFFLINE_COPY=FAILED phase=")
		switch phase {
		case "gate-projection", "mounts", "source-layout", "destination-empty", "source-ownership", "capacity",
			"source-checksum", "staging-copy", "staging-checksum", "destination-publish", "final-checksum":
			return fmt.Errorf("%w: Fleet MySQL copy Pod failed at %s", errReadinessTerminal, phase)
		}
	}
	return fmt.Errorf("%w: Fleet MySQL copy Pod failed at an unreported phase", errReadinessTerminal)
}

func (c client) detachFleetDMCopiedVolumes(ctx context.Context, cm object) error {
	record, err := readFleetDMCutoverRecord(cm)
	if err != nil || record.Phase != "copy-verified" || c.context != "admin@prod" {
		return errors.Join(err, errFleetDMCutoverJournal)
	}
	pod, err := c.get(ctx, "pod", fleetDMNamespace, record.Copy.Pod.Name, true)
	if err != nil || pod != nil && (benchmarkIdentity(pod) != record.Copy.Pod ||
		text(pod, "metadata", "annotations", fleetDMCopyOwner) != record.Run+":"+record.Source) {
		return errors.Join(err, errFleetDMCopyQuiescence)
	}
	if pod != nil && value(pod, "metadata", "deletionTimestamp") == nil {
		path := "/api/v1/namespaces/" + fleetDMNamespace + "/pods/" + record.Copy.Pod.Name
		if err := removeScratch(ctx, c, record.AttemptSource, "pod", fleetDMNamespace, path, pod); err != nil {
			return err
		}
	}
	if err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		return c.verifyFleetDMCopyQuiescence(ctx, record)
	}); err != nil {
		return err
	}
	record.Phase = "copy-detached"
	return c.advanceFleetDMCutover(ctx, cm, record)
}
