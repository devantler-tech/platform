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

const corootClickHouseStageOperation = "stage-coroot-clickhouse-v2"

var errCorootClickHouseStage = errors.New("the ClickHouse V2 staging reservation or its ownership is unverified")

type corootClickHouseStageRecord struct {
	Run, Source, Confirmation, Phase string
	AttemptRun, AttemptSource        string
	Before                           corootClickHouseSourceSet
	Ordinal                          int
	Budget, Claim, Pod, PV, Volume   benchmarkResource
	FreeBytes                        int64
}

func authorizeCorootClickHouseStage(getenv func(string) string) (int, string, error) {
	input, err := authorizeCorootKeeperOperation(getenv, corootClickHouseStageOperation)
	if err != nil || input.Ordinal > 1 {
		return 0, "", errors.Join(err, errCorootClickHouseStage)
	}
	return input.Ordinal, input.Digest, nil
}

func matchesCorootClickHouseStageClaim(observed, desired object) bool {
	return recoveredNativeObject(observed, "v1", "PersistentVolumeClaim", corootClickHouseNamespace) &&
		text(observed, "metadata", "name") == text(desired, "metadata", "name") &&
		text(observed, "metadata", "annotations", corootClickHouseCopyOwner) == text(desired, "metadata", "annotations", corootClickHouseCopyOwner) &&
		value(observed, "metadata", "ownerReferences") == nil && providerRWOFilesystem(observed) &&
		text(observed, "spec", "storageClassName") == "longhorn-v2" &&
		text(observed, "spec", "resources", "requests", "storage") == corootClickHouseDataSize &&
		value(observed, "spec", "dataSource") == nil && value(observed, "spec", "dataSourceRef") == nil
}

type corootClickHouseStage struct {
	c      client
	source string
	cm     object
	record corootClickHouseStageRecord
	disks  []cnpgRecoveryDiskBinding
}

func stageResourceMatches(id benchmarkResource, name, namespace string) bool {
	return id.Name == name && id.Namespace == namespace && isolationUID.MatchString(id.UID)
}

func (r corootClickHouseStageRecord) validate() bool {
	digest, err := corootClickHouseCopyConfirmation(r.Before, r.Ordinal)
	if err != nil || digest != r.Confirmation || !validBenchmarkOwner(r.Run, r.Source) ||
		!validBenchmarkOwner(r.AttemptRun, r.AttemptSource) ||
		!stageResourceMatches(r.Budget, corootClickHouseBudgetName, corootClickHouseNamespace) ||
		(r.Run == r.AttemptRun && r.Source != r.AttemptSource) {
		return false
	}
	var empty benchmarkResource
	claimValid := stageResourceMatches(r.Claim, corootClickHouseClaimStem+r.Run, corootClickHouseNamespace)
	podValid := stageResourceMatches(r.Pod, "coroot-clickhouse-stage-"+r.AttemptRun, corootClickHouseNamespace)
	noVolume := r.PV == empty && r.Volume == empty && r.FreeBytes == 0
	if r.Claim.UID != "" && r.Claim.UID == r.Pod.UID {
		return false
	}
	switch r.Phase {
	case "claim-create-requested":
		return r.Claim == empty && r.Pod == empty && noVolume
	case "probe-create-requested":
		return claimValid && r.Pod == empty && noVolume
	case "probe-started":
		return claimValid && podValid && noVolume
	case "reservation-verified", "staged-detached":
		pvName := "pvc-" + r.Claim.UID
		return claimValid && podValid && stageResourceMatches(r.PV, pvName, "") &&
			stageResourceMatches(r.Volume, pvName, "longhorn-system") && r.PV.UID != r.Volume.UID &&
			r.FreeBytes > 0 && r.FreeBytes <= 35<<30
	default:
		return false
	}
}

func readCorootClickHouseStageRecord(cm object, name string) (corootClickHouseStageRecord, error) {
	var record corootClickHouseStageRecord
	raw := text(cm, "data", "record")
	if !recoveredNativeObject(cm, "v1", "ConfigMap", "longhorn-system") ||
		text(cm, "metadata", "name") != name || len(valueObject(cm, "data")) != 1 ||
		len(raw) > 16<<10 || json.Unmarshal([]byte(raw), &record) != nil || !record.validate() ||
		text(cm, "metadata", "annotations", corootClickHouseCopyOwner) != record.Run+":"+record.Source {
		return record, errCorootClickHouseStage
	}
	canonical, err := json.Marshal(record)
	if err != nil || string(canonical) != raw {
		return record, errCorootClickHouseStage
	}
	return record, nil
}

func (s *corootClickHouseStage) advance(ctx context.Context, next corootClickHouseStageRecord) error {
	if !next.validate() {
		return errCorootClickHouseStage
	}
	name := text(s.cm, "metadata", "name")
	current, err := s.c.get(ctx, "configmap", "longhorn-system", name, false)
	if err != nil || benchmarkIdentity(current) != benchmarkIdentity(s.cm) {
		return errors.Join(err, errCorootClickHouseStage)
	}
	previous, err := readCorootClickHouseStageRecord(current, name)
	if err != nil || previous != s.record {
		return errors.Join(err, errCorootClickHouseStage)
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err := sourceCurrent(ctx, s.c.run, s.source); err != nil {
		return err
	}
	if err := s.c.patch(ctx, "configmap", "longhorn-system", current,
		object{"op": "test", "path": "/data/record", "value": text(current, "data", "record")},
		object{"op": "replace", "path": "/data/record", "value": string(raw)}); err != nil {
		return err
	}
	s.record = next
	return nil
}

func runCorootClickHouseStage(ctx context.Context, c client, run, source string, ordinal int, confirmation string) (corootClickHouseStageRecord, error) {
	var none corootClickHouseStageRecord
	if c.context != "admin@prod" || !validBenchmarkOwner(run, source) || !retentionDigest.MatchString(confirmation) {
		return none, errCorootClickHouseStage
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	before, _, err := readCorootClickHouseSourcesWithStorage(ctx, c, source)
	if err != nil {
		return none, err
	}
	digest, err := corootClickHouseCopyConfirmation(before, ordinal)
	if err != nil || digest != confirmation {
		return none, errCorootClickHouseStage
	}
	budget, err := readCorootClickHouseBudget(ctx, c, before)
	if err != nil {
		return none, err
	}
	member := before.Members[ordinal]
	if err := verifyKeeperCopyHostname(ctx, c, member.Node); err != nil {
		return none, err
	}
	if err := verifyLonghornV2RetainClass(ctx, c); err != nil {
		return none, err
	}
	name := "longhorn-v2-coroot-clickhouse-" + strconv.Itoa(ordinal)
	cm, err := c.get(ctx, "configmap", "longhorn-system", name, true)
	if err != nil {
		return none, err
	}
	stage := corootClickHouseStage{c: c, source: source, cm: cm}
	if cm == nil {
		if err := verifyCorootStageAllocation(ctx, c, name); err != nil {
			return none, err
		}
		stage.record = corootClickHouseStageRecord{
			Run: run, Source: source, Confirmation: confirmation, Phase: "claim-create-requested",
			AttemptRun: run, AttemptSource: source, Before: before, Ordinal: ordinal, Budget: budget,
		}
	} else {
		stage.record, err = readCorootClickHouseStageRecord(cm, name)
		if err != nil || stage.record.Before != before || stage.record.Ordinal != ordinal || stage.record.Confirmation != confirmation ||
			stage.record.Budget != budget ||
			stage.record.AttemptRun == run || previousRunCompleted(ctx, c, stage.record.AttemptRun, stage.record.AttemptSource) != nil {
			return none, errors.Join(err, errCorootClickHouseStage)
		}
	}
	desiredClaim := corootClickHouseStagingClaim(stage.record.Run, stage.record.Source)
	claimName := text(desiredClaim, "metadata", "name")
	claim, err := c.get(ctx, "persistentvolumeclaim", corootClickHouseNamespace, claimName, true)
	if err != nil || claim != nil && (cm == nil || !matchesCorootClickHouseStageClaim(claim, desiredClaim)) ||
		stage.record.Claim.UID != "" && benchmarkIdentity(claim) != stage.record.Claim {
		return none, errors.Join(err, errCorootClickHouseStage)
	}
	if claim != nil {
		claim, err = stage.excludeClaimFromBackup(ctx, claim, desiredClaim)
		if err != nil {
			return none, err
		}
	}
	var allocation *string
	if claim == nil || text(claim, "spec", "volumeName") == "" {
		size := corootClickHouseDataSize
		allocation = &size
	}
	activation := temporaryV2Activation{c: c, source: source, owner: run, pools: c.inventoryPools}
	capacity, err := activation.observeRecoveryStorage(ctx, allocation)
	if err != nil {
		return none, err
	}
	stage.disks = capacity.Disks
	if cm == nil {
		raw, err := json.Marshal(stage.record)
		if err != nil {
			return none, err
		}
		stage.cm, err = c.create(ctx, source, object{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": object{"name": name, "namespace": "longhorn-system", "annotations": object{corootClickHouseCopyOwner: run + ":" + source}},
			"data":     object{"record": string(raw)},
		})
		if err != nil {
			return none, err
		}
	}
	switch stage.record.Phase {
	case "reservation-verified", "staged-detached":
		if err := stage.finish(ctx, member.Node, desiredClaim); err != nil {
			return none, err
		}
	default:
		if err := stage.prepareProbe(ctx, run, source, member.Node, claim, desiredClaim); err != nil {
			return none, err
		}
		if err := stage.verifyProbe(ctx, member.Node, desiredClaim, capacity.Disks); err != nil {
			return none, err
		}
		if err := stage.finish(ctx, member.Node, desiredClaim); err != nil {
			return none, err
		}
	}
	return stage.record, nil
}

func (s *corootClickHouseStage) probe() object {
	r := s.record
	return corootClickHouseStagingPod(r.AttemptRun, r.AttemptSource, r.Before.Members[r.Ordinal].Node, r.Claim.Name)
}

func (s *corootClickHouseStage) probeMatches(ctx context.Context, pod, desired object, node string) bool {
	expected, err := s.c.expectedCopyPodTopology(ctx, pod, desired, node)
	return err == nil && matchStorageCopyVolumePod(pod, pod, expected, corootClickHouseNamespace, corootClickHouseCopyOwner)
}

func (s *corootClickHouseStage) prepareProbe(ctx context.Context, run, source, node string, claim, desiredClaim object) error {
	next := s.record
	if next.Phase == "claim-create-requested" {
		if claim == nil {
			var err error
			claim, err = s.c.create(ctx, source, desiredClaim)
			if err != nil {
				return err
			}
		}
		if !matchesCorootClickHouseStageClaim(claim, desiredClaim) || !corootClickHouseStageBackupExcluded(claim) {
			return errCorootClickHouseStage
		}
		next.Claim = benchmarkIdentity(claim)
	}
	if next.Phase != "claim-create-requested" && next.AttemptRun != run {
		// The preceding protected attempt is terminal. Remove only its exact
		// destination-only probe before writing the new attempt identity.
		if err := s.retireProbe(ctx, node); err != nil {
			return err
		}
	}
	next.AttemptRun, next.AttemptSource = run, source
	next.Pod, next.Phase = benchmarkResource{}, "probe-create-requested"
	if err := s.advance(ctx, next); err != nil {
		return err
	}
	desired := s.probe()
	pod, err := s.c.create(ctx, source, desired)
	if err != nil || !s.probeMatches(ctx, pod, desired, node) {
		return errors.Join(err, errCorootClickHouseStage)
	}
	next.Pod, next.Phase = benchmarkIdentity(pod), "probe-started"
	return s.advance(ctx, next)
}

func (s *corootClickHouseStage) retireProbe(ctx context.Context, node string) error {
	desired := s.probe()
	name := text(desired, "metadata", "name")
	pod, err := s.c.get(ctx, "pod", corootClickHouseNamespace, name, true)
	if err != nil || pod == nil {
		return err
	}
	if s.record.Pod.UID != "" && benchmarkIdentity(pod) == s.record.Pod && text(pod, "metadata", "deletionTimestamp") != "" {
		return waitReadyWithin(ctx, time.Minute, func(ctx context.Context) error {
			pod, err := s.c.get(ctx, "pod", corootClickHouseNamespace, name, true)
			if err != nil || pod == nil {
				return err
			}
			if benchmarkIdentity(pod) != s.record.Pod {
				return errors.Join(errReadinessTerminal, errCorootClickHouseStage)
			}
			return errCorootClickHouseStage
		})
	}
	if !s.probeMatches(ctx, pod, desired, node) || s.record.Pod.UID != "" && benchmarkIdentity(pod) != s.record.Pod {
		return errCorootClickHouseStage
	}
	err = removeScratch(ctx, s.c, s.source, "pod", corootClickHouseNamespace,
		fmt.Sprintf("/api/v1/namespaces/%s/pods/%s", corootClickHouseNamespace, name), pod)
	return err
}

func (s *corootClickHouseStage) verifyProbe(ctx context.Context, node string, desiredClaim object, disks []cnpgRecoveryDiskBinding) error {
	next := s.record
	desired := s.probe()
	if err := waitReadyWithin(ctx, 6*time.Minute, func(ctx context.Context) error {
		pod, err := s.c.get(ctx, "pod", corootClickHouseNamespace, next.Pod.Name, false)
		if err != nil {
			return err
		}
		if benchmarkIdentity(pod) != next.Pod || !s.probeMatches(ctx, pod, desired, node) {
			return errors.Join(errReadinessTerminal, errCorootClickHouseStage)
		}
		if text(pod, "spec", "nodeName") != node || text(pod, "status", "phase") != "Running" || !ready(valueObject(pod, "status")) {
			return errCorootClickHouseStage
		}
		claim, err := s.c.get(ctx, "persistentvolumeclaim", corootClickHouseNamespace, next.Claim.Name, false)
		if err != nil || benchmarkIdentity(claim) != next.Claim || !matchesCorootClickHouseStageClaim(claim, desiredClaim) ||
			!corootClickHouseStageBackupExcluded(claim) ||
			text(claim, "spec", "volumeName") != "pvc-"+next.Claim.UID {
			return errors.Join(err, errCorootClickHouseStage)
		}
		pv, volume, err := readQualifiedV2Attachment(ctx, s.c, claim, node, corootClickHouseNamespace,
			corootClickHouseDataSize, strconv.FormatUint(35*recoveryGiB, 10), disks, errCorootClickHouseStage)
		if err != nil {
			return err
		}
		log, err := s.c.kubectl(ctx, nil, "logs", next.Pod.Name, "--namespace="+corootClickHouseNamespace, "--container=verify")
		count, present := strings.CutPrefix(strings.TrimSpace(string(log)), "COROOT_CLICKHOUSE_DESTINATION=READY bytes=")
		free, parseErr := strconv.ParseInt(count, 10, 64)
		if err != nil || !present || parseErr != nil || free <= 0 || free > 35<<30 {
			return errCorootClickHouseStage
		}
		next.PV, next.Volume, next.FreeBytes = pv, volume, free
		return nil
	}); err != nil {
		return err
	}
	next.Phase = "reservation-verified"
	return s.advance(ctx, next)
}

func (s *corootClickHouseStage) finish(ctx context.Context, node string, desiredClaim object) error {
	r := s.record
	if r.Phase == "reservation-verified" {
		if err := s.retireProbe(ctx, node); err != nil {
			return err
		}
	}
	if err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		return s.verifyDetached(ctx, desiredClaim)
	}); err != nil {
		return err
	}
	after, err := readCorootClickHouseSources(ctx, s.c, s.disks...)
	if err != nil || after != r.Before {
		return errors.Join(err, errCorootClickHouseStage)
	}
	budget, err := readCorootClickHouseBudget(ctx, s.c, after)
	if err != nil || budget != r.Budget {
		return errors.Join(err, errCorootClickHouseStage)
	}
	used, err := readCorootClickHouseUsedBytes(ctx, s.c, after.Members[r.Ordinal], after.Controller, after.Revision)
	if err != nil || used >= r.FreeBytes {
		return errors.Join(err, errCorootClickHouseCopySpace)
	}
	if r.Phase == "staged-detached" {
		return nil
	}
	r.Phase = "staged-detached"
	return s.advance(ctx, r)
}

func (s corootClickHouseStage) verifyDetached(ctx context.Context, desiredClaim object) error {
	r := s.record
	claim, err := s.c.get(ctx, "persistentvolumeclaim", corootClickHouseNamespace, r.Claim.Name, false)
	if err != nil || benchmarkIdentity(claim) != r.Claim || !matchesCorootClickHouseStageClaim(claim, desiredClaim) ||
		!corootClickHouseStageBackupExcluded(claim) ||
		text(claim, "status", "phase") != "Bound" || text(claim, "spec", "volumeName") != r.PV.Name {
		return errors.Join(err, errCorootClickHouseStage)
	}
	pv, err := s.c.get(ctx, "persistentvolume", "", r.PV.Name, false)
	if err != nil || !keeperRetainedPVBinding(pv, r.PV, r.Claim, "longhorn-v2", "driver.longhorn.io", r.Volume.Name) ||
		text(pv, "spec", "capacity", "storage") != corootClickHouseDataSize {
		return errors.Join(err, errCorootClickHouseStage)
	}
	backend, err := s.c.get(ctx, "volumes.longhorn.io", "longhorn-system", r.Volume.Name, false)
	if err != nil || !recoveredNativeObject(backend, "longhorn.io/v1beta2", "Volume", "longhorn-system") ||
		benchmarkIdentity(backend) != r.Volume || text(backend, "spec", "dataEngine") != "v2" ||
		text(backend, "spec", "size") != strconv.FormatUint(35*recoveryGiB, 10) ||
		verifyBenchmarkDetachedBackendState(backend) != nil {
		return errors.Join(err, errCorootClickHouseStage)
	}
	native, err := s.c.get(ctx, "volumeattachments.longhorn.io", "longhorn-system", r.Volume.Name, false)
	if err != nil || !recoveredNativeObject(native, "longhorn.io/v1beta2", "VolumeAttachment", "longhorn-system") ||
		!recoveredVolumeOwner(native, backend) || text(native, "spec", "volume") != r.Volume.Name ||
		!absentOrEmptyMap(value(native, "spec", "attachmentTickets")) ||
		!absentOrEmptyMap(value(native, "status", "attachmentTicketStatuses")) {
		return errors.Join(err, errCorootClickHouseStage)
	}
	pods, err := s.c.list(ctx, "pods", corootClickHouseNamespace)
	if err != nil {
		return err
	}
	for _, pod := range pods {
		if benchmarkIdentity(pod) == r.Pod || podReferencesClaim(pod, r.Claim.Name) {
			return errCorootClickHouseStage
		}
	}
	attachments, err := s.c.list(ctx, "volumeattachments.storage.k8s.io", "")
	if err != nil {
		return err
	}
	for _, attachment := range attachments {
		if text(attachment, "spec", "source", "persistentVolumeName") == r.PV.Name {
			return errCorootClickHouseStage
		}
	}
	return nil
}
