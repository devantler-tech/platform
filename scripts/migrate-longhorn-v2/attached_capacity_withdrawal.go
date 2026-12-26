package main

import (
	"context"
	"errors"
	"time"
)

const withdrawAttachedV2Capacity = "withdraw-attached-v2-capacity"
const attachedRegistrationPath = "/metadata/annotations/storage.platform.devantler.tech~1longhorn-v2-attached-owner"
const attachedDiskPath = "/spec/disks/" + temporaryAttachedDiskName

var errAttachedWithdrawal = errors.New("attached registration withdrawal held; retain compatible recovery tooling until the exact disk is empty and withdrawn")

func (a temporaryV2Activation) withdrawAttachedCapacity(ctx context.Context, selection, artifact, run, source string) error {
	if !validBenchmarkOwner(a.owner, a.source) || a.c.context != "admin@prod" {
		return errAttachedWithdrawal
	}
	receipt, record, err := a.c.readAttachedRegistration(ctx, selection, false)
	if err != nil || record.Run != run || record.Source != source || value(receipt, "immutable") != true {
		return errAttachedWithdrawal
	}
	previous, err := previousMigrationRun(ctx, a.c, run, source)
	if err != nil || text(previous, "path") != ".github/workflows/prepare-longhorn-v2-node.yaml" {
		return errAttachedWithdrawal
	}
	releaseCurrent := func(ctx context.Context) error {
		if _, err := a.c.confirmAttachedV2Release(ctx, artifact); err != nil {
			return err
		}
		return sourceCurrent(ctx, a.c.run, a.source)
	}
	read := func(ctx context.Context) (object, error) {
		current, latest, err := a.c.readAttachedRegistration(ctx, selection, false)
		if err != nil || benchmarkIdentity(current) != benchmarkIdentity(receipt) || latest != record || value(current, "immutable") != true {
			return nil, errAttachedWithdrawal
		}
		node, err := a.c.get(ctx, "nodes.longhorn.io", "longhorn-system", record.Disk.Node, false)
		if err != nil || !recoveredNativeObject(node, "longhorn.io/v1beta2", "Node", "longhorn-system") ||
			text(node, "metadata", "name") != record.Disk.Node || text(node, "metadata", "uid") != record.Disk.NodeUID ||
			text(node, "metadata", "annotations", temporaryActivationOwner) != record.ActivationUID {
			return nil, errAttachedWithdrawal
		}
		return node, nil
	}
	if err := releaseCurrent(ctx); err != nil {
		return err
	}
	node, err := read(ctx)
	if err != nil {
		return err
	}
	readback := func() error {
		return waitReadyWithin(ctx, 2*time.Minute, func(ctx context.Context) error {
			current, err := read(ctx)
			if err != nil || value(current, "spec", "disks", temporaryAttachedDiskName) != nil ||
				text(current, "metadata", "annotations", attachedRegistrationOwner) != "" ||
				text(current, "metadata", "annotations", attachedSchedulingOwner) != "" {
				return errors.Join(errReadinessTerminal, errAttachedWithdrawal)
			}
			registered, err := temporaryRegistrationState(current, record.ActivationUID, selection)
			if err != nil || !registered || value(current, "status", "diskStatus", temporaryAttachedDiskName) != nil {
				return errAttachedWithdrawal
			}
			return nil
		})
	}
	if value(node, "spec", "disks", temporaryAttachedDiskName) == nil {
		return readback()
	}
	state := classifyAttachedRegistrationSpec(node, receipt, record)
	status := valueObject(node, "status", "diskStatus", temporaryAttachedDiskName)
	if !state.sealed() || record.Disk.DiskUUID == "" || text(status, "diskUUID") != record.Disk.DiskUUID {
		return errAttachedWithdrawal
	}
	if state == reserveEnabled {
		if err := a.c.patch(ctx, "nodes.longhorn.io", "longhorn-system", node,
			object{"op": "test", "path": attachedRegistrationPath, "value": benchmarkIdentity(receipt).UID},
			object{"op": "test", "path": attachedSchedulingFlag, "value": true},
			object{"op": "replace", "path": attachedSchedulingFlag, "value": false}); err != nil {
			return err
		}
	}
	if err := a.proveAttachedDiskEmpty(ctx, record.Disk); err != nil {
		return err
	}
	if err := releaseCurrent(ctx); err != nil {
		return err
	}
	node, err = read(ctx)
	if err != nil || classifyAttachedRegistrationSpec(node, receipt, record) != reserveHeld ||
		!attachedDiskReportedEmpty(node, record.Disk) {
		return errAttachedWithdrawal
	}
	changes := []object{
		{"op": "test", "path": attachedRegistrationPath, "value": benchmarkIdentity(receipt).UID},
		{"op": "test", "path": attachedSchedulingFlag, "value": false},
		{"op": "remove", "path": attachedDiskPath},
		{"op": "remove", "path": attachedRegistrationPath},
	}
	if text(node, "metadata", "annotations", attachedSchedulingOwner) != "" {
		changes = append(changes, object{"op": "remove", "path": attachedSchedulingPath})
	}
	if err := a.c.patch(ctx, "nodes.longhorn.io", "longhorn-system", node, changes...); err != nil {
		return err
	}
	return readback()
}

func (a temporaryV2Activation) proveAttachedDiskEmpty(ctx context.Context, disk cnpgRecoveryDiskBinding) error {
	const namespace = "longhorn-system"
	nodes, err := a.c.list(ctx, "nodes.longhorn.io", namespace)
	if err != nil || !recoveredStorageInventory(nodes, "longhorn.io/v1beta2", "Node", namespace) {
		return errAttachedWithdrawal
	}
	replicas, err := a.c.list(ctx, "replicas.longhorn.io", namespace)
	if err != nil || !recoveredStorageInventory(replicas, "longhorn.io/v1beta2", "Replica", namespace) {
		return errAttachedWithdrawal
	}
	snapshot := inventory{storageNodes: nodes, replicas: replicas}
	found := false
	for i, node := range nodes {
		if text(node, "metadata", "uid") == disk.NodeUID {
			if found || !attachedDiskReportedEmpty(node, disk) || projectPendingAdditionalRecoveryDisk(&snapshot, i, disk) != nil {
				return errAttachedWithdrawal
			}
			activation := text(node, "metadata", "annotations", temporaryActivationOwner)
			if registered, err := temporaryRegistrationState(snapshot.storageNodes[i], activation, disk.Selection); err != nil || !registered {
				return errAttachedWithdrawal
			}
			found = true
		}
	}
	if !found {
		return errAttachedWithdrawal
	}
	for _, kind := range []string{"backingimages.longhorn.io", "backingimagedatasources.longhorn.io", "shards.longhorn.io", "shardgroups.longhorn.io"} {
		items, err := a.c.list(ctx, kind, namespace)
		if err != nil || len(items) != 0 {
			return errAttachedWithdrawal
		}
	}
	orphans, err := a.c.list(ctx, "orphans.longhorn.io", namespace)
	if err != nil || !recoveredStorageInventory(orphans, "longhorn.io/v1beta2", "Orphan", namespace) {
		return errAttachedWithdrawal
	}
	for _, orphan := range orphans {
		if owner := text(orphan, "spec", "nodeID"); owner == "" || owner == disk.Node {
			return errAttachedWithdrawal
		}
	}
	return nil
}

func attachedDiskReportedEmpty(node object, disk cnpgRecoveryDiskBinding) bool {
	status := valueObject(node, "status", "diskStatus", temporaryAttachedDiskName)
	replicas, replicaOK := status["scheduledReplica"].(object)
	backing, backingOK := status["scheduledBackingImage"].(object)
	scheduled, scheduledOK := nativeObservationUint(status["storageScheduled"])
	return text(node, "metadata", "name") == disk.Node && text(node, "metadata", "uid") == disk.NodeUID &&
		value(node, "spec", "disks", temporaryAttachedDiskName, "allowScheduling") == false &&
		text(status, "diskUUID") == disk.DiskUUID && text(status, "diskType") == "block" && ready(status) &&
		text(status, "diskPath") == text(blockDisksFor(temporaryAttachedRawID), "longhorn-v2", "path") &&
		scheduledOK && scheduled == 0 && replicaOK && len(replicas) == 0 &&
		(status["scheduledBackingImage"] == nil || backingOK) && len(backing) == 0
}
