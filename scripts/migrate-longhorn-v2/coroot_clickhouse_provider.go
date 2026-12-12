package main

import (
	"context"
	"errors"
	"strconv"
)

func (j corootClickHouseCutoverJournal) readProviderOriginal(ctx context.Context) (object, error) {
	binding := j.record.Rebind
	if j.client.readProviderVolume == nil {
		return nil, errCorootClickHouseCutover
	}
	volume, err := j.client.readProviderVolume(ctx, binding.ProviderID)
	id, parseErr := strconv.ParseUint(binding.ProviderID, 10, 64)
	if err != nil || parseErr != nil || id == 0 || id >= 1<<53 || strconv.FormatUint(id, 10) != binding.ProviderID ||
		value(volume, "id") != float64(id) || value(volume, "size") != float64(35) || text(volume, "status") != "available" ||
		text(volume, "linux_device") != "/dev/disk/by-id/scsi-0HC_Volume_"+binding.ProviderID ||
		text(volume, "labels", "managed-by") != "csi-driver" ||
		text(volume, "labels", "pv-name") != binding.OriginalPV.Name ||
		text(volume, "labels", "pvc-name") != binding.OriginalClaim.Name ||
		text(volume, "labels", "pvc-namespace") != corootClickHouseNamespace {
		return nil, errors.Join(err, errCorootClickHouseCutover)
	}
	return volume, nil
}

func (j corootClickHouseCutoverJournal) verifyProviderAttached(ctx context.Context, node string) error {
	actual, err := j.readProviderOriginal(ctx)
	if err != nil {
		return err
	}
	host, err := j.client.get(ctx, "node", "", node, false)
	if err != nil || !providerCNPGAttachedToNode(providerCNPGOriginal{Node: node}, actual, host) {
		return errors.Join(err, errCorootClickHouseCutover)
	}
	return nil
}

func (j corootClickHouseCutoverJournal) verifyProviderDetached(ctx context.Context) error {
	actual, err := j.readProviderOriginal(ctx)
	assignee, known := actual["assignee"]
	if err != nil || !known || assignee != nil || actual["server"] != nil {
		return errors.Join(err, errCorootClickHouseCutover)
	}
	return nil
}
