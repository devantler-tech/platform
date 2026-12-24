package main

import (
	"context"
	"errors"
	"strconv"
)

var errCorootClickHouseReplicaHeadroom = errors.New("the staged ClickHouse replicas lack verified physical disk headroom for the copy")

func (j corootClickHouseCutoverJournal) verifyStageCopyHeadroom(ctx context.Context, disks []cnpgRecoveryDiskBinding) error {
	target := j.record.Stage.Volume
	if target != j.record.Rebind.Destination {
		return errCorootClickHouseReplicaHeadroom
	}
	volume, err := j.client.get(ctx, "volumes.longhorn.io", "longhorn-system", target.Name, false)
	if err != nil {
		return err
	}
	replicas, err := j.client.list(ctx, "replicas.longhorn.io", "longhorn-system")
	if err != nil {
		return err
	}
	nodes, err := j.client.list(ctx, "nodes.longhorn.io", "longhorn-system")
	if err != nil {
		return err
	}
	if err := verifyBudgetSettings(ctx, j.client); err != nil {
		return err
	}
	return verifyCorootClickHouseReplicaHeadroom(target, volume, replicas, nodes, disks)
}

func verifyCorootClickHouseReplicaHeadroom(target benchmarkResource, volume object, replicas, nodes []object,
	disks []cnpgRecoveryDiskBinding) error {
	const size = 35 * recoveryGiB
	sizeText := strconv.FormatUint(size, 10)
	if !recoveredNativeObject(volume, "longhorn.io/v1beta2", "Volume", "longhorn-system") ||
		benchmarkIdentity(volume) != target || text(volume, "spec", "dataEngine") != "v2" ||
		text(volume, "spec", "size") != sizeText || value(volume, "spec", "numberOfReplicas") != float64(3) ||
		!recoveredStorageInventory(replicas, "longhorn.io/v1beta2", "Replica", "longhorn-system") ||
		!recoveredStorageInventory(nodes, "longhorn.io/v1beta2", "Node", "longhorn-system") {
		return errCorootClickHouseReplicaHeadroom
	}
	byUUID := make(map[string]cnpgRecoveryDiskBinding, len(disks))
	for _, binding := range disks {
		if binding.DiskUUID == "" || byUUID[binding.DiskUUID].DiskUUID != "" {
			return errCorootClickHouseReplicaHeadroom
		}
		byUUID[binding.DiskUUID] = binding
	}
	byNode, err := indexed(nodes)
	if err != nil {
		return errCorootClickHouseReplicaHeadroom
	}
	domains := map[string]bool{}
	for _, replica := range replicas {
		if !recoveredVolumeAssociated(replica, volume) {
			continue
		}
		name := text(replica, "metadata", "name")
		disk := byUUID[text(replica, "spec", "diskID")]
		if disk.Node == "" || domains[disk.Node] || text(replica, "spec", "nodeID") != disk.Node ||
			text(replica, "spec", "volumeName") != target.Name || !recoveredVolumeOwner(replica, volume) ||
			value(replica, "metadata", "deletionTimestamp") != nil ||
			text(replica, "spec", "dataEngine") != "v2" || value(replica, "spec", "active") != true ||
			text(replica, "spec", "volumeSize") != sizeText || !absentOrEmptyString(value(replica, "spec", "failedAt")) ||
			!clickHouseCopyDiskHasHeadroom(byNode[disk.Node], disk, name, size) {
			return errCorootClickHouseReplicaHeadroom
		}
		domains[disk.Node] = true
	}
	if len(domains) != 3 {
		return errCorootClickHouseReplicaHeadroom
	}
	return nil
}

func clickHouseCopyDiskHasHeadroom(node object, binding cnpgRecoveryDiskBinding, replica string, required uint64) bool {
	name := binding.DiskName
	if name == "" {
		name = "longhorn-v2"
	}
	spec := valueObject(node, "spec", "disks", name)
	status := valueObject(node, "status", "diskStatus", name)
	if text(node, "metadata", "uid") != binding.NodeUID || value(node, "metadata", "deletionTimestamp") != nil ||
		value(node, "spec", "evictionRequested") != false ||
		value(spec, "evictionRequested") != false || text(spec, "diskType") != "block" ||
		text(status, "diskType") != "block" || text(status, "diskDriver") != "aio" ||
		text(status, "diskPath") == "" || text(status, "diskPath") != text(spec, "path") ||
		text(status, "diskUUID") != binding.DiskUUID || binding.InstanceManager == "" ||
		text(status, "instanceManagerName") != binding.InstanceManager || !ready(status) {
		return false
	}
	maximum, maxOK := nativeObservationUint(status["storageMaximum"])
	available, availableOK := nativeObservationUint(status["storageAvailable"])
	reserve, reserveOK := nativeObservationUint(spec["storageReserved"])
	scheduled, scheduledOK := nativeObservationUint(value(status, "scheduledReplica", replica))
	// The replica is already charged in Longhorn's scheduler ledger. Preserve
	// the normal physical floor and reserves without charging it there again.
	const margin = 2 * recoveryGiB
	if !maxOK || !availableOK || !reserveOK || !scheduledOK || scheduled != required ||
		available > maximum || available <= maximum/4 || reserve >= available-maximum/4 {
		return false
	}
	return available-maximum/4-reserve > required+margin
}
