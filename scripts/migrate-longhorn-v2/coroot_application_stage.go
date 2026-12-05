package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

func matchesCorootApplicationStageClaim(current, desired object) bool {
	return recoveredNativeObject(current, "v1", "PersistentVolumeClaim", corootApplicationNamespace) &&
		text(current, "metadata", "name") == text(desired, "metadata", "name") &&
		text(current, "metadata", "annotations", corootApplicationCopyOwner) == text(desired, "metadata", "annotations", corootApplicationCopyOwner) &&
		value(current, "metadata", "ownerReferences") == nil && providerRWOFilesystem(current) &&
		text(current, "spec", "storageClassName") == "longhorn-v2" && text(current, "spec", "resources", "requests", "storage") == corootApplicationVolumeSize &&
		value(current, "spec", "dataSource") == nil && value(current, "spec", "dataSourceRef") == nil
}

func runCorootApplicationStage(ctx context.Context, c client, run, source string, ordinal int, confirmation string, recoverProbe bool) (corootApplicationStageRecord, error) {
	var none corootApplicationStageRecord
	if c.context != "admin@prod" || !validBenchmarkOwner(run, source) || ordinal < 0 || ordinal > 1 || !retentionDigest.MatchString(confirmation) {
		return none, errCorootApplicationStage
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	before, err := readCorootApplicationSources(ctx, c)
	if err != nil {
		return none, err
	}
	digest, err := corootApplicationScope(before)
	if err != nil || (!recoverProbe && digest != confirmation) {
		return none, errCorootApplicationStage
	}
	node := before.Members[ordinal].Node.Name
	if err := verifyKeeperCopyHostname(ctx, c, node); err != nil {
		return none, err
	}
	if err := verifyLonghornV2RetainClass(ctx, c); err != nil {
		return none, err
	}
	record := corootApplicationStageRecord{Run: run, Source: source, Confirmation: digest, Phase: "claim-create-requested",
		AttemptRun: run, AttemptSource: source, Before: before, Ordinal: ordinal}
	if !record.validate() {
		return none, errCorootApplicationStage
	}
	cm, err := c.get(ctx, "configmap", "longhorn-system", record.name(), true)
	if err != nil {
		return none, err
	}
	if cm != nil {
		record, err = readCorootApplicationStageRecord(cm, record.name())
		if err != nil || (!recoverProbe && !record.matchesSourceLineage(before)) || record.Ordinal != ordinal ||
			record.AttemptRun == run || previousRunCompleted(ctx, c, record.AttemptRun, record.AttemptSource) != nil {
			return none, errCorootApplicationStage
		}
	} else if recoverProbe {
		return none, errCorootApplicationStage
	}
	wanted := corootApplicationStageClaim(record.Run, record.Source)
	claim, err := c.get(ctx, "persistentvolumeclaim", corootApplicationNamespace, text(wanted, "metadata", "name"), true)
	if err != nil || claim != nil && (cm == nil || !matchesCorootApplicationStageClaim(claim, wanted)) ||
		record.Claim.UID != "" && benchmarkIdentity(claim) != record.Claim {
		return none, errCorootApplicationStage
	}
	var allocation *string
	if claim == nil || text(claim, "spec", "volumeName") == "" {
		size := corootApplicationVolumeSize
		allocation = &size
	}
	if cm == nil || allocation != nil {
		if err := verifyCorootStageAllocation(ctx, c, record.name()); err != nil {
			return none, err
		}
	}
	activation := temporaryV2Activation{c: c, source: source, owner: run, pools: c.inventoryPools}
	capacity, err := activation.observeRecoveryStorage(ctx, allocation)
	if err != nil {
		return none, err
	}
	if cm == nil {
		raw, err := json.Marshal(record)
		if err != nil {
			return none, err
		}
		cm, err = c.create(ctx, source, object{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": object{"name": record.name(), "namespace": "longhorn-system",
				"annotations": object{corootApplicationCopyOwner: run + ":" + source}},
			"data": object{"record": string(raw)},
		})
		if err != nil {
			return none, err
		}
	}
	stage := corootApplicationStage{c: c, source: source, cm: cm, record: record}
	if recoverProbe {
		if err := stage.recoverProbe(ctx, confirmation, before, wanted); err != nil {
			return none, err
		}
		fmt.Printf("COROOT_APPLICATION_V2_PROBE_RECOVERY=VERIFIED ordinal=%d confirmation=%s destination=RETAINED\n", ordinal, confirmation)
	}
	if record.Phase != "reservation-verified" && record.Phase != "staged-detached" {
		if err := stage.prepareProbe(ctx, run, source, node, claim, wanted); err != nil {
			return none, err
		}
		if err := stage.verifyProbe(ctx, node, wanted, capacity.Disks); err != nil {
			return none, err
		}
	}
	if err := stage.finish(ctx, wanted, before, capacity.Disks); err != nil {
		return none, err
	}
	return stage.record, nil
}

func (s *corootApplicationStage) probe() object {
	r := s.record
	return corootApplicationStagePod(r.AttemptRun, r.AttemptSource, r.Run, r.Before.Members[r.Ordinal].Node.Name)
}

func (s *corootApplicationStage) matchesProbe(ctx context.Context, pod object, node string) bool {
	approved, err := s.c.expectedCopyPodTopology(ctx, pod, s.probe(), node)
	return err == nil && matchStorageCopyVolumePod(pod, pod, approved, corootApplicationNamespace, corootApplicationCopyOwner)
}

func (s *corootApplicationStage) retireProbe(ctx context.Context, node string) error {
	p := s.probe()
	name := text(p, "metadata", "name")
	pod, err := s.c.get(ctx, "pod", corootApplicationNamespace, name, true)
	if err != nil || pod == nil {
		return err
	}
	if !s.matchesProbe(ctx, pod, node) || s.record.Pod.UID != "" && benchmarkIdentity(pod) != s.record.Pod {
		return errCorootApplicationStage
	}
	path := fmt.Sprintf("/api/v1/namespaces/%s/pods/%s", corootApplicationNamespace, name)
	return removeScratch(ctx, s.c, s.source, "pod", corootApplicationNamespace, path, pod)
}

func (s *corootApplicationStage) prepareProbe(ctx context.Context, run, source, node string, claim, wanted object) error {
	next := s.record
	if next.Phase == "claim-create-requested" {
		if claim == nil {
			var err error
			claim, err = s.c.create(ctx, source, wanted)
			if err != nil {
				return err
			}
		}
		if !matchesCorootApplicationStageClaim(claim, wanted) {
			return errCorootApplicationStage
		}
		next.Claim = benchmarkIdentity(claim)
	} else if err := s.retireProbe(ctx, node); err != nil {
		return err
	}
	next.AttemptRun, next.AttemptSource = run, source
	next.Pod, next.Phase = benchmarkResource{}, "probe-create-requested"
	if err := s.advance(ctx, next); err != nil {
		return err
	}
	pod, err := s.c.create(ctx, source, s.probe())
	if err != nil || !s.matchesProbe(ctx, pod, node) {
		return errors.Join(err, errCorootApplicationStage)
	}
	next.Pod, next.Phase = benchmarkIdentity(pod), "probe-started"
	return s.advance(ctx, next)
}

func (s *corootApplicationStage) verifyProbe(ctx context.Context, node string, wanted object, disks []cnpgRecoveryDiskBinding) error {
	next := s.record
	err := waitReadyWithin(ctx, 6*time.Minute, func(ctx context.Context) error {
		pod, err := s.c.get(ctx, "pod", corootApplicationNamespace, next.Pod.Name, false)
		if err != nil {
			return err
		}
		if benchmarkIdentity(pod) != next.Pod || !s.matchesProbe(ctx, pod, node) {
			return errors.Join(errReadinessTerminal, errCorootApplicationStage)
		}
		if text(pod, "spec", "nodeName") != node || text(pod, "status", "phase") != "Running" || !ready(valueObject(pod, "status")) {
			return errCorootApplicationStage
		}
		claim, err := s.c.get(ctx, "persistentvolumeclaim", corootApplicationNamespace, next.Claim.Name, false)
		if err != nil || !matchesCorootApplicationStageClaim(claim, wanted) || benchmarkIdentity(claim) != next.Claim {
			return errors.Join(errReadinessTerminal, errCorootApplicationStage)
		}
		pv, volume, err := readQualifiedV2Attachment(ctx, s.c, claim, node, corootApplicationNamespace, corootApplicationVolumeSize,
			strconv.FormatUint(10*recoveryGiB, 10), disks, errCorootApplicationStage)
		if err != nil {
			return err
		}
		log, err := s.c.kubectl(ctx, nil, "logs", next.Pod.Name, "--namespace="+corootApplicationNamespace, "--container=verify")
		count, present := strings.CutPrefix(strings.TrimSpace(string(log)), "COROOT_APPLICATION_DESTINATION=READY bytes=")
		free, parseErr := strconv.ParseUint(count, 10, 64)
		if err != nil || !present || parseErr != nil || free == 0 || free > 10*recoveryGiB {
			return errCorootApplicationStage
		}
		next.PV, next.Volume, next.FreeBytes = pv, volume, free
		return nil
	})
	if err != nil {
		return err
	}
	next.Phase = "reservation-verified"
	return s.advance(ctx, next)
}

func (s *corootApplicationStage) finish(ctx context.Context, wanted object, before corootApplicationSources, disks []cnpgRecoveryDiskBinding) error {
	r := s.record
	if r.Phase == "reservation-verified" {
		if err := s.retireProbe(ctx, r.Before.Members[r.Ordinal].Node.Name); err != nil {
			return err
		}
	}
	if err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		return s.verifyDetachedReservation(ctx, wanted, disks)
	}); err != nil {
		return err
	}
	current, err := readCorootApplicationSources(ctx, s.c)
	if err != nil || current != before {
		return errors.Join(err, errCorootApplicationStage)
	}
	if err := verifyCorootStageDisks(ctx, s.c, disks); err != nil {
		return err
	}
	if err := s.verifyDetachedReservation(ctx, wanted, disks); err != nil {
		return err
	}
	if r.Phase == "staged-detached" {
		return nil
	}
	r.Phase = "staged-detached"
	return s.advance(ctx, r)
}

func (s *corootApplicationStage) verifyDetachedReservation(ctx context.Context, wanted object, disks []cnpgRecoveryDiskBinding) error {
	r := s.record
	claim, err := s.c.get(ctx, "persistentvolumeclaim", corootApplicationNamespace, r.Claim.Name, false)
	if err != nil || benchmarkIdentity(claim) != r.Claim || !matchesCorootApplicationStageClaim(claim, wanted) ||
		text(claim, "status", "phase") != "Bound" || text(claim, "spec", "volumeName") != r.PV.Name {
		return errors.Join(errReadinessTerminal, errCorootApplicationStage)
	}
	pv, err := s.c.get(ctx, "persistentvolume", "", r.PV.Name, false)
	if err != nil || !keeperRetainedPVBinding(pv, r.PV, r.Claim, "longhorn-v2", "driver.longhorn.io", r.Volume.Name) ||
		text(pv, "status", "phase") != "Bound" || text(pv, "spec", "capacity", "storage") != corootApplicationVolumeSize {
		return errors.Join(errReadinessTerminal, errCorootApplicationStage)
	}
	backend, err := s.c.get(ctx, "volumes.longhorn.io", "longhorn-system", r.Volume.Name, false)
	if err != nil || !recoveredNativeObject(backend, "longhorn.io/v1beta2", "Volume", "longhorn-system") ||
		benchmarkIdentity(backend) != r.Volume || text(backend, "spec", "dataEngine") != "v2" ||
		text(backend, "spec", "size") != strconv.FormatUint(10*recoveryGiB, 10) {
		return errors.Join(errReadinessTerminal, errCorootApplicationStage)
	}
	if err := verifyBenchmarkDetachedBackendState(backend); err != nil {
		return err
	}
	robustness := text(backend, "status", "robustness")
	if (robustness != "healthy" && robustness != "unknown") || value(backend, "spec", "numberOfReplicas") != float64(3) {
		return errCorootApplicationStage
	}
	replicas, err := s.c.list(ctx, "replicas.longhorn.io", "longhorn-system")
	if err != nil || !recoveredStorageInventory(replicas, "longhorn.io/v1beta2", "Replica", "longhorn-system") ||
		!corootApplicationStagedCopies(backend, replicas, disks) {
		return errCorootApplicationStage
	}
	if err := s.verifyNoLonghornTickets(ctx, backend); err != nil {
		return err
	}
	pods, err := s.c.list(ctx, "pods", corootApplicationNamespace)
	if err != nil {
		return err
	}
	for _, pod := range pods {
		if benchmarkIdentity(pod) == r.Pod || podReferencesClaim(pod, r.Claim.Name) {
			return errCorootApplicationStage
		}
	}
	return s.verifyNoCSIAttachments(ctx, r.PV.Name, r.Volume.Name)
}

func (s *corootApplicationStage) verifyNoLonghornTickets(ctx context.Context, backend object) error {
	name := benchmarkIdentity(backend).Name
	ticket, err := s.c.get(ctx, "volumeattachments.longhorn.io", "longhorn-system", name, false)
	if err != nil || !recoveredNativeObject(ticket, "longhorn.io/v1beta2", "VolumeAttachment", "longhorn-system") ||
		!recoveredVolumeOwner(ticket, backend) || text(ticket, "spec", "volume") != name ||
		!absentOrEmptyMap(value(ticket, "spec", "attachmentTickets")) || !absentOrEmptyMap(value(ticket, "status", "attachmentTicketStatuses")) {
		return errors.Join(err, errCorootApplicationStage)
	}
	return nil
}

func (s *corootApplicationStage) verifyNoCSIAttachments(ctx context.Context, pv, volume string) error {
	attachments, err := s.c.list(ctx, "volumeattachments.storage.k8s.io", "")
	if err != nil {
		return err
	}
	for _, attachment := range attachments {
		if text(attachment, "spec", "source", "persistentVolumeName") == pv ||
			text(attachment, "spec", "source", "inlineVolumeSpec", "csi", "volumeHandle") == volume {
			return errCorootApplicationStage
		}
	}
	return nil
}

func corootApplicationStagedCopies(backend object, replicas []object, disks []cnpgRecoveryDiskBinding) bool {
	nodesByDisk := make(map[string]string, len(disks))
	for _, disk := range disks {
		if disk.DiskUUID == "" || disk.Node == "" || nodesByDisk[disk.DiskUUID] != "" {
			return false
		}
		nodesByDisk[disk.DiskUUID] = disk.Node
	}
	name, size := text(backend, "metadata", "name"), text(backend, "spec", "size")
	nodes := map[string]bool{}
	for _, replica := range replicas {
		if !recoveredVolumeAssociated(replica, backend) {
			continue
		}
		node := text(replica, "spec", "nodeID")
		if value(replica, "metadata", "deletionTimestamp") != nil ||
			!recoveredVolumeOwner(replica, backend) || text(replica, "spec", "volumeName") != name ||
			text(replica, "spec", "volumeSize") != size || text(replica, "spec", "dataEngine") != "v2" ||
			node == "" || nodes[node] || nodesByDisk[text(replica, "spec", "diskID")] != node ||
			value(replica, "spec", "active") != true || text(replica, "spec", "healthyAt") == "" ||
			!absentOrEmptyString(value(replica, "spec", "failedAt")) || text(replica, "status", "currentState") != "stopped" {
			return false
		}
		nodes[node] = true
	}
	return len(nodes) == 3
}
