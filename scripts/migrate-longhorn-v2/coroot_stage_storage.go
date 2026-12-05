package main

import (
	"context"
	"errors"
	"strconv"
)

var errOtherCorootStage = errors.New("another Coroot destination reservation is unfinished or unverified")

// The protected production workflow serializes allocation. An interrupted
// attempt also retains its reservation after it releases that workflow slot.
func verifyCorootStageAllocation(ctx context.Context, c client, current string) error {
	for ordinal := 0; ordinal < 2; ordinal++ {
		app := corootApplicationStageRecord{Ordinal: ordinal}.name()
		if app != current {
			cm, err := c.get(ctx, "configmap", "longhorn-system", app, true)
			if err != nil {
				return errors.Join(errOtherCorootStage, err)
			}
			if cm != nil {
				record, err := readCorootApplicationStageRecord(cm, app)
				if err != nil || record.Phase != "staged-detached" {
					return errOtherCorootStage
				}
			}
		}
		clickhouse := "longhorn-v2-coroot-clickhouse-" + strconv.Itoa(ordinal)
		if clickhouse == current {
			continue
		}
		cm, err := c.get(ctx, "configmap", "longhorn-system", clickhouse, true)
		if err != nil {
			return errors.Join(errOtherCorootStage, err)
		}
		if cm != nil {
			record, err := readCorootClickHouseStageRecord(cm, clickhouse)
			if err != nil || record.Ordinal != ordinal || record.Phase != "staged-detached" {
				return errOtherCorootStage
			}
		}
	}
	return nil
}

func verifyCorootStageDisks(ctx context.Context, c client, disks []cnpgRecoveryDiskBinding) error {
	nodes, err := c.list(ctx, "nodes.longhorn.io", "longhorn-system")
	if err != nil {
		return errors.Join(err, errCorootApplicationStage)
	}
	storage, err := indexed(nodes)
	if err != nil || len(disks) == 0 {
		return errors.Join(err, errCorootApplicationStage)
	}
	for _, disk := range disks {
		node := storage[disk.Node]
		name := disk.DiskName
		if name == "" {
			name = "longhorn-v2"
		}
		status := valueObject(node, "status", "diskStatus", name)
		if !recoveredNativeObject(node, "longhorn.io/v1beta2", "Node", "longhorn-system") ||
			text(node, "metadata", "uid") != disk.NodeUID || disk.DiskUUID == "" || disk.InstanceManager == "" ||
			text(status, "diskUUID") != disk.DiskUUID || text(status, "instanceManagerName") != disk.InstanceManager {
			return errCorootApplicationStage
		}
	}
	return nil
}
