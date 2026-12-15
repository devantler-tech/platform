package main

import (
	"errors"
	"strconv"
	"strings"
)

const (
	attachedStorageOwnerLabel  = "longhorn-v2-attachment-run"
	attachedStorageSourceLabel = "longhorn-v2-attachment-source"
)

var errAttachedRawDisk = errors.New("the new Hetzner backing disk and blank Talos device are unverified")

type attachedRawDiskPlan struct {
	VolumeID, ServerID, SizeGB int64
	Run, Source                string
	Temporary                  *temporaryV2Binding
}

func bindOwnedAttachedProviderVolume(plan attachedRawDiskPlan, node, provider object) (path, boot string, err error) {
	if plan.VolumeID < 1 || plan.ServerID < 1 || plan.VolumeID > (1<<53)-1 || plan.ServerID > (1<<53)-1 ||
		plan.SizeGB < 10 || plan.SizeGB > 10000 || !validBenchmarkOwner(plan.Run, plan.Source) {
		return "", "", errAttachedRawDisk
	}
	if !recoveredNativeObject(node, "v1", "Node", "") || !recoveryAttachedNodeMatches(plan, node) ||
		!ready(valueObject(node, "status")) || value(node, "spec", "unschedulable") == true {
		return "", "", errAttachedRawDisk
	}
	path = providerDeviceLink + strconv.FormatInt(plan.VolumeID, 10)
	providerID := "hcloud://" + strconv.FormatInt(plan.ServerID, 10)
	boot = text(node, "status", "nodeInfo", "bootID")
	assignee, legacyServer := valueObject(provider, "assignee"), provider["server"]
	if !isolationUID.MatchString(boot) || text(node, "spec", "providerID") != providerID ||
		provider["id"] != float64(plan.VolumeID) || text(assignee, "type") != "server" ||
		assignee["id"] != float64(plan.ServerID) || legacyServer != nil && legacyServer != float64(plan.ServerID) ||
		provider["size"] != float64(plan.SizeGB) || text(provider, "status") != "available" ||
		!absentOrEmptyString(value(provider, "format")) || text(provider, "linux_device") != path ||
		text(provider, "labels", attachedStorageOwnerLabel) != plan.Run ||
		text(provider, "labels", attachedStorageSourceLabel) != plan.Source {
		return "", "", errAttachedRawDisk
	}
	// Provider custody survives removal of the Kubernetes PV. A device
	// bearing CSI ownership cannot qualify as a new raw disk.
	labels := valueObject(provider, "labels")
	for _, key := range []string{"pv-name", "pvc-name", "pvc-namespace"} {
		if _, claimed := labels[key]; claimed {
			return "", "", errAttachedRawDisk
		}
	}
	if text(labels, "managed-by") == "csi-driver" {
		return "", "", errAttachedRawDisk
	}
	return path, boot, nil
}

func recoveryAttachedNodeMatches(plan attachedRawDiskPlan, node object) bool {
	name := text(node, "metadata", "name")
	b := plan.Temporary
	if b == nil {
		return inventoryTarget.MatchString(name)
	}
	// A temporary actor passes a fresh activation binding from the protected
	// read of the complete enrolled pool. No unregistered autoscaled node can
	// qualify using its hostname or a provider label alone.
	role := attachedTemporaryPoolRole(b.Selection)
	return role != "" && strings.HasPrefix(name, "autoscale-longhorn-"+role+"-") &&
		text(node, "metadata", "labels", migrationPoolLabel) == role &&
		b.Name == name && b.NodeUID == text(node, "metadata", "uid") &&
		b.ProviderID == text(node, "spec", "providerID") &&
		b.BootID == text(node, "status", "nodeInfo", "bootID") &&
		isolationUID.MatchString(b.MachineUUID) && strings.EqualFold(b.MachineUUID, text(node, "status", "nodeInfo", "systemUUID")) &&
		isolationUID.MatchString(b.LonghornUID) && isolationUID.MatchString(b.EphemeralUUID) &&
		isolationUID.MatchString(b.RawPartitionUUID) && isolationUID.MatchString(b.PreparationUID)
}

func attachedTemporaryPoolRole(selection string) string {
	switch selection {
	case "temporary-v1-1", "temporary-v1-2":
		return "v1"
	case "temporary-v2-1":
		return "v2"
	default:
		return ""
	}
}
