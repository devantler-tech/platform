package main

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/devantler-tech/platform/internal/strictjson"
)

const attachedRegistrationOwner = "storage.platform.devantler.tech/longhorn-v2-attached-owner"

type attachedRegistration struct {
	Version           int
	Run, Source       string
	ActivationUID     string
	PreparationUID    string
	PreparationDigest string
	PartitionUUID     string
	Disk              cnpgRecoveryDiskBinding
}

func attachedRegistrationName(selection string) string {
	return "longhorn-v2-register-attached-" + selection
}

func (c client) readAttachedRegistration(ctx context.Context, selection string, optional bool) (object, attachedRegistration, error) {
	var zero attachedRegistration
	if attachedTemporaryPoolRole(selection) != "v1" {
		return nil, zero, errTemporaryActivation
	}
	name := attachedRegistrationName(selection)
	cm, err := c.get(ctx, "configmap", "longhorn-system", name, optional)
	if err != nil || cm == nil {
		return cm, zero, err
	}
	data := valueObject(cm, "data")
	raw := []byte(text(data, "record"))
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	var record attachedRegistration
	if !recoveredNativeObject(cm, "v1", "ConfigMap", "longhorn-system") || text(cm, "metadata", "name") != name ||
		len(data) != 1 || len(raw) > 8192 || strictjson.Validate(raw, nil) != nil || decoder.Decode(&record) != nil ||
		record.Version != 1 || !validBenchmarkOwner(record.Run, record.Source) || record.Disk.Selection != selection ||
		record.Disk.DiskName != temporaryAttachedDiskName || !inventoryTemporaryNode.MatchString(record.Disk.Node) ||
		!isolationUID.MatchString(record.Disk.NodeUID) || !isolationUID.MatchString(record.ActivationUID) ||
		!isolationUID.MatchString(record.PreparationUID) || !isolationUID.MatchString(record.PartitionUUID) ||
		!retentionDigest.MatchString(record.PreparationDigest) || !kubeName.MatchString(record.Disk.InstanceManager) ||
		(value(cm, "immutable") == true) != (record.Disk.DiskUUID != "") ||
		(record.Disk.DiskUUID != "" && !isolationUID.MatchString(record.Disk.DiskUUID)) {
		return nil, zero, errTemporaryActivation
	}
	return cm, record, nil
}

func reviewedAttachedDisk(raw any) bool {
	return reviewedAdditionalRecoveryDisk(raw, temporaryAttachedRawID)
}

func attachedRegistrationDiskSpec(schedulable bool) object {
	spec := valueObject(blockDisksFor(temporaryAttachedRawID), "longhorn-v2")
	spec["allowScheduling"] = schedulable
	return spec
}

func classifyAttachedRegistration(storage, receipt object, record attachedRegistration) reserveState {
	if text(storage, "status", "diskStatus", "longhorn-v2", "instanceManagerName") != record.Disk.InstanceManager {
		return reserveUnproven
	}
	return classifyAttachedRegistrationSpec(storage, receipt, record)
}

func classifyAttachedRegistrationSpec(storage, receipt object, record attachedRegistration) reserveState {
	if !recoveredNativeObject(storage, "longhorn.io/v1beta2", "Node", "longhorn-system") ||
		text(storage, "metadata", "name") != record.Disk.Node || text(storage, "metadata", "uid") != record.Disk.NodeUID ||
		text(storage, "metadata", "annotations", temporaryActivationOwner) != record.ActivationUID {
		return reserveUnproven
	}
	owner := text(storage, "metadata", "annotations", attachedRegistrationOwner)
	sealed := value(receipt, "immutable") == true
	disks := valueObject(storage, "spec", "disks")
	extra, exists := disks[temporaryAttachedDiskName]
	if !exists {
		if sealed || owner != "" || value(storage, "status", "diskStatus", temporaryAttachedDiskName) != nil {
			return reserveUnproven
		}
		return reserveAbsent
	}
	if owner == "" || owner != text(receipt, "metadata", "uid") || !reviewedAttachedDisk(extra) {
		return reserveUnproven
	}
	enabled := value(disks, temporaryAttachedDiskName, "allowScheduling") == true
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
