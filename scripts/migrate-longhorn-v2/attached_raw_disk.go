package main

import (
	"errors"
	"fmt"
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
}

type attachedRawDiskProof struct {
	Node         benchmarkResource
	BootID       string
	Path, Device string
	Size         int64
}

// Bind a new, workflow-owned provider volume to a blank Talos block device.
// The caller authenticates the Talos reading against this Node and boot.
func qualifyAttachedRawDisk(plan attachedRawDiskPlan, node, provider object, disks, discovered []object) (attachedRawDiskProof, error) {
	var zero attachedRawDiskProof
	if plan.VolumeID < 1 || plan.ServerID < 1 || plan.VolumeID > (1<<53)-1 || plan.ServerID > (1<<53)-1 ||
		plan.SizeGB < 10 || plan.SizeGB > 10000 || !validBenchmarkOwner(plan.Run, plan.Source) {
		return zero, errAttachedRawDisk
	}
	if !recoveredNativeObject(node, "v1", "Node", "") || !inventoryTarget.MatchString(text(node, "metadata", "name")) ||
		!ready(valueObject(node, "status")) || value(node, "spec", "unschedulable") == true {
		return zero, errAttachedRawDisk
	}
	path := "/dev/disk/by-id/scsi-0HC_Volume_" + strconv.FormatInt(plan.VolumeID, 10)
	providerID := "hcloud://" + strconv.FormatInt(plan.ServerID, 10)
	boot := text(node, "status", "nodeInfo", "bootID")
	assignee, legacyServer := valueObject(provider, "assignee"), provider["server"]
	if !isolationUID.MatchString(boot) || text(node, "spec", "providerID") != providerID ||
		provider["id"] != float64(plan.VolumeID) || text(assignee, "type") != "server" ||
		assignee["id"] != float64(plan.ServerID) || legacyServer != nil && legacyServer != float64(plan.ServerID) ||
		provider["size"] != float64(plan.SizeGB) || text(provider, "status") != "available" ||
		!absentOrEmptyString(value(provider, "format")) || text(provider, "linux_device") != path ||
		text(provider, "labels", attachedStorageOwnerLabel) != plan.Run ||
		text(provider, "labels", attachedStorageSourceLabel) != plan.Source {
		return zero, errAttachedRawDisk
	}
	var selected object
	for _, disk := range disks {
		links, _ := value(disk, "spec", "symlinks").([]any)
		for _, link := range links {
			if link == path {
				if selected != nil {
					return zero, errAttachedRawDisk
				}
				selected = disk
			}
		}
	}
	device := text(selected, "spec", "dev_path")
	bytes, sizeKnown := v1CapacityBytes(value(selected, "spec", "size"))
	if text(selected, "metadata", "type") != "Disks.block.talos.dev" || text(selected, "spec", "model") != "Volume" ||
		!strings.HasPrefix(device, "/dev/") || value(selected, "spec", "readonly") == true ||
		value(selected, "spec", "cdrom") == true || !sizeKnown || bytes < plan.SizeGB*1_000_000_000 ||
		bytes > plan.SizeGB<<30 || !blankAttachedDevice(device, discovered) {
		return zero, errAttachedRawDisk
	}
	return attachedRawDiskProof{Node: benchmarkIdentity(node), BootID: boot, Path: path, Device: device, Size: bytes}, nil
}

func blankAttachedDevice(device string, discovered []object) bool {
	initial := 0
	for _, volume := range discovered {
		parent := text(volume, "spec", "parent_dev_path")
		if parent == device || text(volume, "spec", "parent") == strings.TrimPrefix(device, "/dev/") {
			return false
		}
		if text(volume, "spec", "dev_path") != device {
			continue
		}
		if text(volume, "metadata", "type") != "DiscoveredVolumes.block.talos.dev" ||
			text(volume, "spec", "type") != "disk" || !absentOrEmptyString(value(volume, "spec", "uuid")) ||
			!absentOrEmptyString(value(volume, "spec", "label")) || value(volume, "spec", "filesystem_block_size") != nil ||
			!absentOrEmptyString(value(volume, "spec", "partition_uuid")) {
			return false
		}
		initial++
	}
	return initial == 1
}

func attachedRawVolumeConfig(proof attachedRawDiskProof) (object, error) {
	const pathPrefix = "/dev/disk/by-id/scsi-0HC_Volume_"
	rawID, validPrefix := strings.CutPrefix(proof.Path, pathPrefix)
	id, parseErr := strconv.ParseInt(rawID, 10, 64)
	sizeGiB := (proof.Size >> 30) - 2
	if !validPrefix || parseErr != nil || id < 1 || strconv.FormatInt(id, 10) != rawID ||
		!inventoryTarget.MatchString(proof.Node.Name) || !isolationUID.MatchString(proof.Node.UID) ||
		!isolationUID.MatchString(proof.BootID) || sizeGiB < 7 {
		return nil, errAttachedRawDisk
	}
	match := fmt.Sprintf("!system_disk && %q in disk.symlinks", proof.Path)
	size := strconv.FormatInt(sizeGiB, 10) + "GiB"
	return object{
		"apiVersion": "v1alpha1", "kind": "RawVolumeConfig", "name": "lh-attached-" + rawID,
		"provisioning": object{"diskSelector": object{"match": match}, "minSize": size, "maxSize": size, "grow": false},
		"encryption":   object{"provider": "luks2", "keys": []any{object{"slot": 0, "nodeID": object{}, "lockToState": true}}},
	}, nil
}
