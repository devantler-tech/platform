package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

const temporaryReserveRegistrationOperation = "register-retained-v2-capacity"

func authorizeTemporaryReserveRegistration(getenv func(string) string) error {
	if getenv("LONGHORN_V2_OPERATION") != temporaryReserveRegistrationOperation ||
		getenv("LONGHORN_V2_NODE") != temporaryReserveSelection || getenv("LONGHORN_V2_DATABASE") != "" {
		return errTemporaryActivation
	}
	return authorizeWorkflow(getenv, temporaryReserveRegistrationOperation+":"+temporaryReserveSelection)
}

func retainedReserveDiskSpec(schedulable bool) object {
	spec := blockDisks()["longhorn-v2"].(object)
	spec["allowScheduling"] = schedulable
	return spec
}

func reviewedReserveDisk(raw any) bool {
	return reviewedAdditionalRecoveryDisk(raw, "r-longhorn")
}

func reviewedAdditionalRecoveryDisk(raw any, rawID string) bool {
	disk, ok := raw.(object)
	enabled, hasFlag := disk["allowScheduling"].(bool)
	spec := valueObject(blockDisksFor(rawID), "longhorn-v2")
	spec["allowScheduling"] = enabled
	return ok && hasFlag && reviewedBlockDisk(raw, spec)
}

func retainedReserveRegistrationChanges(storage object, receiptUID string) []object {
	var changes []object
	if value(storage, "metadata", "annotations") == nil {
		changes = append(changes, object{"op": "add", "path": "/metadata/annotations", "value": object{}})
	}
	return append(changes,
		object{"op": "add", "path": "/metadata/annotations/" + strings.ReplaceAll(temporaryReserveOwner, "/", "~1"), "value": receiptUID},
		object{"op": "add", "path": "/spec/disks/" + temporaryReserveDiskName, "value": retainedReserveDiskSpec(false)},
	)
}

// reserveState is the only classification of the retained disk's lifecycle.
// Disk pressure is a placement condition and never changes this state. Each
// operation names the states it accepts:
//
//	first registration    absent
//	seal its identity     pending, with no pending archive
//	enable scheduling     held, with the current source and no pending archive
//	runtime and archives  held or enabled; pending is left out
//	rollback              held or enabled, without the current source
type reserveState int

const (
	reserveUnproven reserveState = iota
	reserveAbsent                // no disk and no owner on the worker
	reservePending               // owned and disabled, with no sealed identity
	reserveHeld                  // sealed and disabled; may retain replicas
	reserveEnabled               // sealed and open to new placements
)

func (s reserveState) sealed() bool { return s == reserveHeld || s == reserveEnabled }

// classifyReserve joins the worker to the exact receipt and its record. It
// reads only identity and intent, so every caller shares the same answer.
func classifyReserve(storage, receipt object, record temporaryReserveRegistration) reserveState {
	if text(storage, "metadata", "name") != record.Disk.Node || text(storage, "metadata", "uid") != record.Disk.NodeUID ||
		value(storage, "metadata", "deletionTimestamp") != nil || record.ActivationUID == "" ||
		text(storage, "metadata", "annotations", temporaryActivationOwner) != record.ActivationUID {
		return reserveUnproven
	}
	owner := text(storage, "metadata", "annotations", temporaryReserveOwner)
	sealed := value(receipt, "immutable") == true
	if sealed != (record.Disk.DiskUUID != "") {
		return reserveUnproven
	}
	disk, exists := valueObject(storage, "spec", "disks")[temporaryReserveDiskName]
	if !exists {
		if owner != "" || sealed || value(storage, "status", "diskStatus", temporaryReserveDiskName) != nil {
			return reserveUnproven
		}
		return reserveAbsent
	}
	if owner == "" || owner != text(receipt, "metadata", "uid") || !reviewedReserveDisk(disk) {
		return reserveUnproven
	}
	enabled := value(valueObject(storage, "spec", "disks"), temporaryReserveDiskName, "allowScheduling") == true
	switch {
	case sealed && enabled:
		return reserveEnabled
	case sealed:
		return reserveHeld
	case enabled:
		return reserveUnproven
	default:
		return reservePending
	}
}

func (a temporaryV2Activation) reserveRegistrationSnapshot(ctx context.Context, receipt object, record temporaryReserveRegistration) (object, error) {
	if err := verifyBudgetSettings(ctx, a.c); err != nil {
		return nil, err
	}
	if err := verifyV2Settings(ctx, a.c); err != nil {
		return nil, err
	}
	s, err := a.c.snapshot(ctx)
	if err != nil || a.verifyTemporaryReserveNative(ctx, s, record) != nil {
		return nil, errTemporaryActivation
	}
	storage, err := projectReserveRegistration(&s, receipt, record)
	if err != nil {
		return nil, err
	}
	if err := observedAttachedRecoveryDisks(ctx, a.c, &s, a.pools); err != nil {
		return nil, err
	}
	managers, err := a.c.list(ctx, "instancemanagers.longhorn.io", "longhorn-system")
	if err != nil || verifyV2Runtime(s, managers, a.pools, v2ManagerImage) != nil {
		return nil, errTemporaryActivation
	}
	return storage, nil
}

// The unsealed addition must stay empty and scheduling-disabled. A sealed
// disk stays part of the runtime even when its scheduling flag is off.
func projectReserveRegistration(s *inventory, receipt object, record temporaryReserveRegistration) (object, error) {
	var storage object
	for i, item := range s.storageNodes {
		spec := valueObject(item, "spec", "disks")
		_, exists := spec[temporaryReserveDiskName]
		owner := text(item, "metadata", "annotations", temporaryReserveOwner)
		if text(item, "metadata", "name") != record.Disk.Node {
			if exists || owner != "" || value(item, "status", "diskStatus", temporaryReserveDiskName) != nil {
				return nil, errTemporaryActivation
			}
			continue
		}
		state := classifyReserve(item, receipt, record)
		if storage != nil || state == reserveUnproven ||
			text(item, "status", "diskStatus", "longhorn-v2", "instanceManagerName") != record.Disk.InstanceManager {
			return nil, errTemporaryActivation
		}
		storage = item
		if state == reserveAbsent {
			continue
		}
		if state.sealed() {
			s.reserve = &record.Disk
			continue
		}
		if err := projectPendingAdditionalRecoveryDisk(s, i, record.Disk); err != nil {
			return nil, err
		}
	}
	if storage == nil {
		return nil, errTemporaryActivation
	}
	return storage, nil
}

// A pending disk must be closed and have no replicas before the primary
// runtime can ignore it. A known disk UUID must also be unique in the fleet.
func projectPendingAdditionalRecoveryDisk(s *inventory, i int, binding cnpgRecoveryDiskBinding) error {
	item := s.storageNodes[i]
	diskUUID := text(item, "status", "diskStatus", binding.DiskName, "diskUUID")
	disk := valueObject(item, "spec", "disks", binding.DiskName)
	diskPath := text(disk, "path")
	if diskPath == "" || value(disk, "allowScheduling") != false {
		return errTemporaryActivation
	}
	for _, node := range s.storageNodes {
		for key, status := range valueObject(node, "status", "diskStatus") {
			details, _ := status.(object)
			owned := text(node, "metadata", "uid") == binding.NodeUID && key == binding.DiskName
			if !owned && diskUUID != "" && text(details, "diskUUID") == diskUUID {
				return errTemporaryActivation
			}
		}
	}
	for _, replica := range s.replicas {
		if (diskUUID != "" && text(replica, "spec", "diskID") == diskUUID) ||
			(text(replica, "spec", "nodeID") == binding.Node && text(replica, "spec", "diskPath") == diskPath) {
			return errTemporaryActivation
		}
	}
	copyNode := maps.Clone(item)
	copySpec, copyStatus := maps.Clone(valueObject(item, "spec")), maps.Clone(valueObject(item, "status"))
	copyDisks, copyDiskStatus := maps.Clone(valueObject(copySpec, "disks")), maps.Clone(valueObject(copyStatus, "diskStatus"))
	delete(copyDisks, binding.DiskName)
	delete(copyDiskStatus, binding.DiskName)
	copySpec["disks"], copyStatus["diskStatus"] = copyDisks, copyDiskStatus
	copyNode["spec"], copyNode["status"] = copySpec, copyStatus
	s.storageNodes[i] = copyNode
	return nil
}

func inactiveReserveDisk(storage object, planned cnpgRecoveryDiskBinding) (cnpgRecoveryDiskBinding, error) {
	return inactiveAdditionalRecoveryDisk(storage, planned, temporaryReserveDiskName, "r-longhorn",
		(permanentRawDiskGiB-1)*recoveryGiB, permanentRawDiskGiB*recoveryGiB)
}

func inactiveAdditionalRecoveryDisk(storage object, planned cnpgRecoveryDiskBinding, diskName, rawID string,
	minimumBytes, maximumBytes uint64) (cnpgRecoveryDiskBinding, error) {
	status := valueObject(storage, "status", "diskStatus", diskName)
	uuid := text(status, "diskUUID")
	maximum, maxOK := nativeObservationUint(status["storageMaximum"])
	available, availableOK := nativeObservationUint(status["storageAvailable"])
	scheduled, scheduledOK := nativeObservationUint(status["storageScheduled"])
	replicas, replicasOK := status["scheduledReplica"].(object)
	backing, backingOK := status["scheduledBackingImage"].(object)
	if !isolationUID.MatchString(uuid) || (planned.DiskUUID != "" && planned.DiskUUID != uuid) ||
		uuid == text(storage, "status", "diskStatus", "longhorn-v2", "diskUUID") ||
		text(status, "instanceManagerName") != planned.InstanceManager ||
		text(status, "diskPath") != text(blockDisksFor(rawID), "longhorn-v2", "path") ||
		text(status, "diskType") != "block" || text(status, "diskDriver") != "aio" || !ready(status) ||
		!cnpgCondition(object{"status": status}, "Schedulable") ||
		!maxOK || !availableOK || !scheduledOK || maximum > maximumBytes ||
		maximum < minimumBytes || available > maximum || scheduled > maximum ||
		!replicasOK || (status["scheduledBackingImage"] != nil && !backingOK) || len(backing) != 0 {
		return cnpgRecoveryDiskBinding{}, errTemporaryActivation
	}
	// Only an unsealed disk must be empty. A resume has already matched the
	// sealed identity and every retained replica in the runtime snapshot.
	if planned.DiskUUID == "" && (maximum-available > 2*recoveryGiB || scheduled != 0 || len(replicas) != 0) {
		return cnpgRecoveryDiskBinding{}, errTemporaryActivation
	}
	planned.DiskUUID = uuid
	return planned, nil
}

func disabledAdditionalDiskReplicasMatch(binding cnpgRecoveryDiskBinding, status object, replicas []object) bool {
	_, size, valid := recoveryAdditionalDiskLayout(binding)
	ledger, ok := status["scheduledReplica"].(object)
	maximum, maxOK := nativeObservationUint(status["storageMaximum"])
	scheduled, scheduledOK := nativeObservationUint(status["storageScheduled"])
	if !valid || !ok || !maxOK || !scheduledOK || maximum == 0 || maximum > size*recoveryGiB || scheduled > maximum {
		return false
	}
	path := text(status, "diskPath")
	seen := map[string]bool{}
	var total uint64
	for _, replica := range replicas {
		diskID := text(replica, "spec", "diskID")
		sameLocation := text(replica, "spec", "nodeID") == binding.Node && text(replica, "spec", "diskPath") == path
		if diskID != binding.DiskUUID && !sameLocation {
			continue
		}
		name := text(replica, "metadata", "name")
		size, err := strconv.ParseUint(text(replica, "spec", "volumeSize"), 10, 64)
		assigned, known := nativeObservationUint(ledger[name])
		if !recoveredNativeObject(replica, "longhorn.io/v1beta2", "Replica", "longhorn-system") ||
			diskID != binding.DiskUUID || !sameLocation || text(replica, "spec", "dataEngine") != "v2" ||
			name == "" || seen[name] || err != nil || size == 0 || size > maximum-total || !known || assigned != size {
			return false
		}
		seen[name] = true
		total += size
	}
	return len(seen) == len(ledger) && total == scheduled
}

// requireReserveReceipt proves only ownership, which is all a rollback needs. A
// receipt that differs is terminal; one that could not be read is worth a retry.
func (a temporaryV2Activation) requireReserveReceipt(ctx context.Context, receipt object, record temporaryReserveRegistration) error {
	current, latest, err := readTemporaryReserveRegistration(ctx, a.c, false)
	if err != nil && !errors.Is(err, errTemporaryActivation) {
		return err
	}
	if err != nil || benchmarkIdentity(current) != benchmarkIdentity(receipt) || latest != record ||
		text(current, "metadata", "resourceVersion") != text(receipt, "metadata", "resourceVersion") {
		return errors.Join(errReadinessTerminal, errTemporaryActivation)
	}
	return nil
}

func (a temporaryV2Activation) requireReserveRegistration(ctx context.Context, receipt object, record temporaryReserveRegistration) error {
	if err := a.requireReserveReceipt(ctx, receipt, record); err != nil {
		return err
	}
	return sourceCurrent(ctx, a.c.run, a.source)
}

// requireReserveChange gates each write that exposes the reserve to other
// operations. The shared workflow concurrency group keeps another archive
// recovery from starting between this read and the write.
func (a temporaryV2Activation) requireReserveChange(ctx context.Context, receipt object, record temporaryReserveRegistration) error {
	if err := a.requireSettledArchives(ctx, record.Disk); err != nil {
		return err
	}
	return a.requireReserveRegistration(ctx, receipt, record)
}

// An unfinished archive recovery is bound to the disks it recorded and has no
// way to accept a copy on a disk added later. Finish or clean it up first.
func (a temporaryV2Activation) requireSettledArchives(ctx context.Context, reserve cnpgRecoveryDiskBinding) error {
	for _, source := range cnpgArchiveSources() {
		cm, err := a.c.get(ctx, "configmap", "longhorn-system", "longhorn-v2-db-proof-"+source.Name, true)
		if err != nil {
			return err
		}
		if cm == nil {
			continue
		}
		_, proof, err := readCNPGProof(ctx, a.c, source.Name)
		if err != nil {
			return err
		}
		settled := proof.Cleaned || proof.Storage == nil ||
			proof.Phase == cnpgArchiveCredentialRetired && proof.RestoreVerified && validateCNPGRestoreReceipt(proof) == nil ||
			reserve.DiskUUID != "" && slices.Contains(proof.Storage.Disks, reserve)
		if !settled {
			return errors.New("an unfinished database recovery is bound to the current disks: " + source.Name)
		}
	}
	return nil
}

func (a temporaryV2Activation) reserveRegistrationPlan(ctx context.Context) (object, temporaryReserveRegistration, error) {
	if err := a.observeUnusedReserve(ctx); err != nil {
		return nil, temporaryReserveRegistration{}, err
	}
	qualified, err := a.observeRecoveryStorage(ctx, nil)
	if err != nil {
		return nil, temporaryReserveRegistration{}, err
	}
	target := qualified.Targets[temporaryReserveSelection]
	for _, disk := range qualified.Disks {
		if disk.Selection == temporaryReserveSelection && disk.DiskName == "" {
			disk.DiskName, disk.DiskUUID = temporaryReserveDiskName, ""
			record := temporaryReserveRegistration{Version: 1, Source: a.source, Run: a.owner, Disk: disk,
				ActivationUID: qualified.Activation.UID, PreparationUID: target.PreparationUID}
			if err := a.requireSettledArchives(ctx, record.Disk); err != nil {
				return nil, temporaryReserveRegistration{}, err
			}
			data, err := json.Marshal(record)
			if err != nil {
				return nil, temporaryReserveRegistration{}, err
			}
			plan, err := a.c.create(ctx, a.source, object{
				"apiVersion": "v1", "kind": "ConfigMap",
				"metadata": object{"namespace": "longhorn-system", "name": temporaryReserveJournal},
				"data":     object{"record": string(data)},
			})
			if err != nil {
				return nil, temporaryReserveRegistration{}, err
			}
			return plan, record, a.requireReserveRegistration(ctx, plan, record)
		}
	}
	return nil, temporaryReserveRegistration{}, errTemporaryActivation
}

// freshReserveNode reads the worker again right before a write. Longhorn updates
// its status every few minutes, which is less than the checks before a write
// can take, so the version those checks started from is often refused. Only the
// status may have moved: any other intent or ownership stops the write.
func (a temporaryV2Activation) freshReserveNode(ctx context.Context, checked, receipt object, record temporaryReserveRegistration) (object, error) {
	storage, err := a.c.get(ctx, "nodes.longhorn.io", "longhorn-system", record.Disk.Node, false)
	if err != nil {
		return nil, err
	}
	state := classifyReserve(storage, receipt, record)
	if state == reserveUnproven || state != classifyReserve(checked, receipt, record) ||
		!recoveryJSONEqual(value(storage, "spec"), value(checked, "spec")) ||
		text(storage, "status", "diskStatus", "longhorn-v2", "instanceManagerName") != record.Disk.InstanceManager {
		return nil, errTemporaryActivation
	}
	return storage, nil
}

func (a temporaryV2Activation) registerRetainedReserve(ctx context.Context) (err error) {
	phase := "registration-record"
	defer func() {
		if err != nil {
			err = fmt.Errorf("retained reserve registration held: phase=%s: %w", phase, err)
		}
	}()
	if a.c.context != "admin@prod" || !validBenchmarkOwner(a.owner, a.source) {
		return errTemporaryActivation
	}
	receipt, record, err := readTemporaryReserveRegistration(ctx, a.c, true)
	if err != nil {
		return err
	}
	if receipt == nil {
		phase = "reserve-plan"
		receipt, record, err = a.reserveRegistrationPlan(ctx)
	} else if record.Run != a.owner || record.Source != a.source {
		err = verifyTemporaryReserveRun(ctx, a.c, record)
	}
	if err != nil {
		return err
	}
	phase = "storage-runtime"
	storage, err := a.reserveRegistrationSnapshot(ctx, receipt, record)
	if err != nil {
		if value(receipt, "immutable") == true {
			return a.disableUnprovenReserve(ctx, receipt, record, err)
		}
		return err
	}
	state := classifyReserve(storage, receipt, record)
	if state == reserveAbsent {
		phase = "disabled-registration"
		if err := a.observeUnusedReserve(ctx); err != nil {
			return err
		}
		if err := a.requireReserveChange(ctx, receipt, record); err != nil {
			return err
		}
		if storage, err = a.freshReserveNode(ctx, storage, receipt, record); err != nil {
			return err
		}
		if err := a.c.patch(ctx, "nodes.longhorn.io", "longhorn-system", storage, retainedReserveRegistrationChanges(storage, text(receipt, "metadata", "uid"))...); err != nil {
			return err
		}
	}
	if state == reserveEnabled {
		return a.requireReserveRegistration(ctx, receipt, record)
	}
	phase = "ready-disk"
	var disk cnpgRecoveryDiskBinding
	if err := waitReadyWithin(ctx, 4*time.Minute, func(ctx context.Context) error {
		storage, err = a.reserveRegistrationSnapshot(ctx, receipt, record)
		if err != nil {
			return err
		}
		disk, err = inactiveReserveDisk(storage, record.Disk)
		return err
	}); err != nil {
		return err
	}
	if record.Disk.DiskUUID == "" {
		phase = "seal-identity"
		receipt, record, err = a.sealReserveRegistration(ctx, receipt, record, disk)
		if err != nil {
			return err
		}
	}
	phase = "enable-scheduling"
	storage, err = a.reserveRegistrationSnapshot(ctx, receipt, record)
	fresh, diskErr := inactiveReserveDisk(storage, record.Disk)
	if err != nil || diskErr != nil || fresh != record.Disk || classifyReserve(storage, receipt, record) != reserveHeld {
		return errTemporaryActivation
	}
	if err := a.requireReserveChange(ctx, receipt, record); err != nil {
		return err
	}
	if storage, err = a.freshReserveNode(ctx, storage, receipt, record); err != nil {
		return err
	}
	if fresh, err = inactiveReserveDisk(storage, record.Disk); err != nil || fresh != record.Disk {
		return errTemporaryActivation
	}
	path := "/spec/disks/" + temporaryReserveDiskName + "/allowScheduling"
	if err := a.c.patch(ctx, "nodes.longhorn.io", "longhorn-system", storage,
		object{"op": "test", "path": path, "value": false},
		object{"op": "replace", "path": path, "value": true}); err != nil {
		return a.disableUnprovenReserve(ctx, receipt, record, err)
	}
	phase = "readback"
	err = waitReadyWithin(ctx, 4*time.Minute, func(ctx context.Context) error {
		current, err := a.reserveRegistrationSnapshot(ctx, receipt, record)
		if err != nil || classifyReserve(current, receipt, record) != reserveEnabled {
			return errTemporaryActivation
		}
		return a.requireReserveRegistration(ctx, receipt, record)
	})
	if err != nil {
		return a.disableUnprovenReserve(ctx, receipt, record, err)
	}
	return nil
}

// Stop new placements if the post-enable native proof fails. Leave the disk,
// its identity receipt and any replicas in place for a protected retry. Closing
// the disk needs its exact receipt and owner, not the current source: main may
// move after the enable commits, and that must not leave placements open.
func (a temporaryV2Activation) disableUnprovenReserve(ctx context.Context, receipt object, record temporaryReserveRegistration, cause error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 75*time.Second)
	defer cancel()
	held := errors.New("the reserve scheduling rollback is unverified")
	if value(receipt, "immutable") != true || record.Disk.DiskUUID == "" {
		return errors.Join(cause, held)
	}
	read := func(ctx context.Context) (object, bool, error) {
		storage, err := a.c.get(ctx, "nodes.longhorn.io", "longhorn-system", record.Disk.Node, false)
		if err != nil {
			return nil, false, err
		}
		state := classifyReserve(storage, receipt, record)
		if !recoveredNativeObject(storage, "longhorn.io/v1beta2", "Node", "longhorn-system") || !state.sealed() {
			return nil, false, errors.Join(errReadinessTerminal, held)
		}
		return storage, state == reserveEnabled, nil
	}
	path := "/spec/disks/" + temporaryReserveDiskName + "/allowScheduling"
	err := waitReadyWithin(ctx, 60*time.Second, func(ctx context.Context) error {
		if err := a.requireReserveReceipt(ctx, receipt, record); err != nil {
			return err
		}
		storage, enabled, err := read(ctx)
		if err != nil || !enabled {
			return err
		}
		if err := a.c.patch(ctx, "nodes.longhorn.io", "longhorn-system", storage,
			object{"op": "test", "path": path, "value": true},
			object{"op": "replace", "path": path, "value": false}); err != nil {
			return err
		}
		_, enabled, err = read(ctx)
		if err != nil || enabled {
			return held
		}
		return nil
	})
	if err != nil {
		return errors.Join(cause, held, err)
	}
	return errors.Join(cause, errors.New("reserve scheduling is disabled"))
}

func (a temporaryV2Activation) sealReserveRegistration(ctx context.Context, receipt object, record temporaryReserveRegistration, disk cnpgRecoveryDiskBinding) (object, temporaryReserveRegistration, error) {
	if err := a.requireReserveChange(ctx, receipt, record); err != nil {
		return nil, temporaryReserveRegistration{}, err
	}
	sealed := record
	sealed.Run, sealed.Source, sealed.Disk = a.owner, a.source, disk
	data, err := json.Marshal(sealed)
	if err != nil {
		return nil, temporaryReserveRegistration{}, err
	}
	if err := a.c.patch(ctx, "configmap", "longhorn-system", receipt,
		object{"op": "replace", "path": "/data/record", "value": string(data)},
		object{"op": "add", "path": "/immutable", "value": true}); err != nil {
		return nil, temporaryReserveRegistration{}, err
	}
	current, actual, err := readTemporaryReserveRegistration(ctx, a.c, false)
	if err != nil || benchmarkIdentity(current) != benchmarkIdentity(receipt) || actual != sealed || value(current, "immutable") != true {
		return nil, temporaryReserveRegistration{}, errTemporaryActivation
	}
	return current, actual, nil
}
