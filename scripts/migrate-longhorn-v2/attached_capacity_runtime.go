package main

import (
	"context"
	"strconv"
	"strings"

	"github.com/devantler-tech/platform/internal/longhorninventory"
)

func observedAttachedRecoveryDisks(ctx context.Context, c client, s *inventory, pools map[string]migrationPool) error {
	bindings := map[string]temporaryV2Binding{}
	var activationUID string
	for i, storage := range s.storageNodes {
		_, hasDisk := valueObject(storage, "spec", "disks")[temporaryAttachedDiskName]
		if !hasDisk && text(storage, "metadata", "annotations", attachedRegistrationOwner) == "" &&
			value(storage, "status", "diskStatus", temporaryAttachedDiskName) == nil {
			continue
		}
		if len(bindings) == 0 {
			activation, record, err := (temporaryV2Activation{c: c}).read(ctx)
			if err != nil || activation == nil || !record.Completed {
				return errTemporaryActivation
			}
			activationUID = text(activation, "metadata", "uid")
			assignment := recordedAssignment(record.Targets)
			for _, selection := range temporaryV2Selections {
				if attachedTemporaryPoolRole(selection) != "v1" {
					continue
				}
				binding := record.Targets[selection]
				name, _, err := resolveTemporaryAssignedTarget(selection, s.nodes, pools, assignment)
				if err != nil || name != binding.Name {
					return errTemporaryActivation
				}
				bindings[name] = binding
			}
		}
		name := text(storage, "metadata", "name")
		binding, found := bindings[name]
		if !found {
			return errTemporaryActivation
		}
		receipt, record, err := c.readAttachedRegistration(ctx, binding.Selection, false)
		if err != nil {
			return err
		}
		if record.ActivationUID != activationUID || record.Disk.NodeUID != binding.LonghornUID {
			return errTemporaryActivation
		}
		state := classifyAttachedRegistration(storage, receipt, record)
		switch {
		case state == reservePending:
			if err := projectPendingAdditionalRecoveryDisk(s, i, record.Disk); err != nil {
				return err
			}
		case state.sealed():
			if (state == reserveEnabled && !c.attachedSchedulingProbe.accepts(storage)) ||
				s.attached[name].DiskUUID != "" || verifyAttachedRegistrationNative(ctx, c, *s, record) != nil {
				return errTemporaryActivation
			}
			if s.attached == nil {
				s.attached = map[string]cnpgRecoveryDiskBinding{}
			}
			s.attached[name] = record.Disk
		default:
			return errTemporaryActivation
		}
	}
	return nil
}

func verifyAttachedRegistrationNative(ctx context.Context, c client, s inventory, record attachedRegistration) error {
	run, err := previousMigrationRun(ctx, c, record.Run, record.Source)
	if err != nil || text(run, "path") != ".github/workflows/prepare-longhorn-v2-node.yaml" {
		return errTemporaryActivation
	}
	a := temporaryV2Activation{c: c, reader: c.reader}
	activation, registered, err := a.read(ctx)
	binding := registered.Targets[record.Disk.Selection]
	if err != nil || !registered.Completed || record.ActivationUID != text(activation, "metadata", "uid") ||
		record.Disk.Node != binding.Name || record.Disk.NodeUID != binding.LonghornUID {
		return errTemporaryActivation
	}
	cm, err := c.get(ctx, "configmap", "longhorn-system", attachedPreparationIntentName(binding.Selection), false)
	owner, errOwner := decodeAttachedPreparation(cm, binding.Selection)
	if err != nil || errOwner != nil || owner.Intent.UID != record.PreparationUID || owner.NodeUID != binding.NodeUID {
		return errTemporaryActivation
	}
	originalBinding := binding
	originalBinding.BootID = owner.BootID
	plan := attachedRawDiskPlan{VolumeID: owner.VolumeID, SizeGB: attachedCapacityGB, Run: owner.AcquisitionRun,
		Source: owner.AcquisitionSource, Temporary: &originalBinding}
	acquired, err := c.readAttachedCapacityIntent(ctx, plan)
	if err != nil || text(acquired, "metadata", "uid") != owner.AcquisitionUID ||
		text(acquired, "data", "activation") != record.ActivationUID {
		return errTemporaryActivation
	}
	nodes, err := indexed(s.nodes)
	if err != nil {
		return errTemporaryActivation
	}
	node := nodes[binding.Name]
	address, err := verifyNode(node, journal{Target: binding.Name, NodeUID: binding.NodeUID, ProviderID: binding.ProviderID,
		MachineUUID: binding.MachineUUID}, true)
	if err != nil {
		return errTemporaryActivation
	}
	binding.BootID = text(node, "status", "nodeInfo", "bootID")
	plan.Temporary = &binding
	// Linux can renumber the device after a boot. Its provider alias and
	// encrypted partition UUID must still name the same enrolled disk.
	current, err := readProviderDevices(ctx, c, address)
	devicePath := current[strconv.FormatInt(owner.VolumeID, 10)]
	if err != nil || devicePath == "" {
		return errTemporaryActivation
	}
	observation := attachedRawDiskObservation{
		AttachedDiskReport: longhorninventory.AttachedDiskReport{Digest: owner.Observation, SizeBytes: attachedDeviceSizeBytes},
		Plan:               plan, Address: address, DevicePath: devicePath,
	}
	selector, err := attachedDiskSelector(owner.VolumeID)
	if err != nil {
		return errTemporaryActivation
	}
	config, err := c.talosResource(ctx, address, "volumeconfig", temporaryAttachedRawID)
	if err != nil || !matchesAttachedVolumeConfig(config, selector) {
		return errTemporaryActivation
	}
	volume, err := c.talosVolume(ctx, address, temporaryAttachedRawID)
	if err != nil || !matchesPreparedAttachedVolume(volume, observation) ||
		strings.ToLower(text(volume, "spec", "partitionUUID")) != record.PartitionUUID {
		return errTemporaryActivation
	}
	_, err = a.attachedSystemVolumes(ctx, observation)
	return err
}
