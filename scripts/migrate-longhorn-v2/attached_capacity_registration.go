package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
)

const registerAttachedV2Capacity = "register-attached-v2-capacity"

var errAttachedRegistration = errors.New("temporary V2 disk registration held; verify the protected preparation and registration receipts")

type attachedRegistrationInput struct {
	Run, Source, Digest string
}

func authorizeAttachedRegistration(getenv func(string) string) (attachedRegistrationInput, error) {
	var zero attachedRegistrationInput
	selection := getenv("LONGHORN_V2_NODE")
	confirmation := getenv("LONGHORN_V2_CONFIRM")
	fields := strings.Split(confirmation, ":")
	if getenv("LONGHORN_V2_OPERATION") != registerAttachedV2Capacity || getenv("LONGHORN_V2_DATABASE") != "" ||
		getenv("GITHUB_ACTOR") != "devantler" || attachedTemporaryPoolRole(selection) != "v1" ||
		len(fields) != 5 || fields[0] != registerAttachedV2Capacity || fields[1] != selection ||
		!validBenchmarkOwner(fields[2], fields[3]) || fields[2] == getenv("GITHUB_RUN_ID") || !retentionDigest.MatchString(fields[4]) {
		return zero, errAttachedRegistration
	}
	if err := authorizeWorkflow(getenv, confirmation); err != nil {
		return zero, err
	}
	return attachedRegistrationInput{Run: fields[2], Source: fields[3], Digest: fields[4]}, nil
}

func (a temporaryV2Activation) registerAttachedCapacity(ctx context.Context, transport http.RoundTripper,
	token, selection, artifact string, input attachedRegistrationInput) (attachedRegistration, error) {
	var zero attachedRegistration
	if !validBenchmarkOwner(a.owner, a.source) || a.c.context != "admin@prod" {
		return zero, errAttachedRegistration
	}
	if _, err := a.c.confirmAttachedV2Release(ctx, artifact); err != nil {
		return zero, err
	}
	qualified, err := a.observeRecoveryStorage(ctx, nil)
	if err != nil {
		return zero, err
	}
	binding, found := qualified.Targets[selection]
	if !found {
		return zero, errAttachedRegistration
	}
	owner, err := a.c.readAttachedPreparation(ctx, selection)
	if err != nil || owner.Run != input.Run || owner.Source != input.Source {
		return zero, errAttachedRegistration
	}
	if err := verifyAttachedPreparationRun(ctx, a.c, owner); err != nil {
		return zero, errAttachedRegistration
	}
	currentMedia := func(ctx context.Context) (string, error) {
		media, err := a.observePreparedAttachedMedia(ctx, transport, token, binding, owner)
		if err != nil {
			return "", err
		}
		digest, err := preparedAttachedVolumeDigest(media.Observation, owner.Intent, media.Volume)
		if err != nil || digest != input.Digest || media.Activation != qualified.Activation.UID {
			return "", errAttachedRegistration
		}
		currentOwner, err := a.c.readAttachedPreparation(ctx, selection)
		if err != nil || currentOwner != owner {
			return "", errAttachedRegistration
		}
		return strings.ToLower(text(media.Volume, "spec", "partitionUUID")), nil
	}
	partition, err := currentMedia(ctx)
	if err != nil {
		return zero, err
	}
	planned := attachedRegistration{
		Version: 1, Run: a.owner, Source: a.source, ActivationUID: qualified.Activation.UID,
		PreparationUID: owner.Intent.UID, PreparationDigest: input.Digest, PartitionUUID: partition,
	}
	for _, disk := range qualified.Disks {
		if disk.Selection == selection && disk.DiskName == "" {
			planned.Disk = disk
			planned.Disk.DiskName, planned.Disk.DiskUUID = temporaryAttachedDiskName, ""
		}
	}
	if planned.Disk.Node != binding.Name || planned.Disk.NodeUID != binding.LonghornUID {
		return zero, errAttachedRegistration
	}
	receipt, record, err := a.c.readAttachedRegistration(ctx, selection, true)
	if err != nil {
		return zero, err
	}
	if receipt == nil {
		if !attachedCapacitySlotAvailable(qualified.Disks, selection) {
			return zero, errAttachedRegistration
		}
		data, err := json.Marshal(planned)
		if err != nil {
			return zero, err
		}
		created, err := a.c.create(ctx, a.source, object{"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": object{"name": attachedRegistrationName(selection), "namespace": "longhorn-system"},
			"data":     object{"record": string(data)}})
		if err != nil {
			return zero, err
		}
		receipt, record, err = a.c.readAttachedRegistration(ctx, selection, false)
		if err != nil || benchmarkIdentity(receipt) != benchmarkIdentity(created) || record != planned {
			return zero, errAttachedRegistration
		}
	} else {
		planned.Run, planned.Source, planned.Disk.DiskUUID = record.Run, record.Source, record.Disk.DiskUUID
		if planned != record {
			return zero, errAttachedRegistration
		}
		previous, err := previousMigrationRun(ctx, a.c, record.Run, record.Source)
		if err != nil || text(previous, "path") != ".github/workflows/prepare-longhorn-v2-node.yaml" {
			return zero, errAttachedRegistration
		}
	}
	recheck := func(ctx context.Context) (object, reserveState, error) {
		current, latest, err := a.c.readAttachedRegistration(ctx, selection, false)
		if err != nil || benchmarkIdentity(current) != benchmarkIdentity(receipt) || latest != record {
			return nil, reserveUnproven, errAttachedRegistration
		}
		storage, err := a.c.get(ctx, "nodes.longhorn.io", "longhorn-system", binding.Name, false)
		if err != nil {
			return nil, reserveUnproven, err
		}
		return storage, classifyAttachedRegistration(storage, current, latest), nil
	}
	_, state, err := recheck(ctx)
	if err != nil {
		return zero, err
	}
	switch state {
	case reserveAbsent:
		if err := a.requireAttachedRegistrationChange(ctx, record, artifact, currentMedia); err != nil {
			return zero, err
		}
		storage, state, err := recheck(ctx)
		if err != nil || state != reserveAbsent {
			return zero, errAttachedRegistration
		}
		var changes []object
		if value(storage, "metadata", "annotations") == nil {
			changes = append(changes, object{"op": "add", "path": "/metadata/annotations", "value": object{}})
		}
		changes = append(changes,
			object{"op": "add", "path": "/metadata/annotations/" + strings.ReplaceAll(attachedRegistrationOwner, "/", "~1"), "value": text(receipt, "metadata", "uid")},
			object{"op": "add", "path": "/spec/disks/" + temporaryAttachedDiskName, "value": attachedRegistrationDiskSpec(false)})
		if err := a.c.patch(ctx, "nodes.longhorn.io", "longhorn-system", storage, changes...); err != nil {
			return zero, err
		}
	case reservePending, reserveHeld:
	default:
		return zero, errAttachedRegistration
	}
	var disk cnpgRecoveryDiskBinding
	err = waitReadyWithin(ctx, 4*time.Minute, func(ctx context.Context) error {
		current, state, err := recheck(ctx)
		if err != nil || state != reservePending && state != reserveHeld {
			return errReadinessTerminal
		}
		disk, err = readAttachedRegistrationDisk(current, record.Disk)
		return err
	})
	if err != nil {
		return zero, err
	}
	if record.Disk.DiskUUID != "" {
		if disk != record.Disk {
			return zero, errAttachedRegistration
		}
		if err := a.requireAttachedRegistrationChange(ctx, record, artifact, currentMedia); err != nil {
			return zero, err
		}
		return record, nil
	}
	// Qualify the whole pool with the still-disabled disk excluded. This
	// checks that its UUID is unique and no Replica was assigned before seal.
	currentPool, err := a.observeRecoveryStorage(ctx, nil)
	if err != nil || !recoveryJSONEqual(qualified, currentPool) {
		return zero, errAttachedRegistration
	}
	if err := a.requireAttachedRegistrationChange(ctx, record, artifact, currentMedia); err != nil {
		return zero, err
	}
	storage, state, err := recheck(ctx)
	if err != nil || state != reservePending {
		return zero, errAttachedRegistration
	}
	currentDisk, err := readAttachedRegistrationDisk(storage, record.Disk)
	if err != nil || currentDisk != disk {
		return zero, errAttachedRegistration
	}
	sealed := record
	sealed.Run, sealed.Source, sealed.Disk = a.owner, a.source, disk
	data, err := json.Marshal(sealed)
	if err != nil {
		return zero, err
	}
	if err := a.c.patch(ctx, "configmap", "longhorn-system", receipt,
		object{"op": "replace", "path": "/data/record", "value": string(data)},
		object{"op": "add", "path": "/immutable", "value": true}); err != nil {
		return zero, err
	}
	record = sealed
	currentStorage, current, err := recheck(ctx)
	if err != nil || current != reserveHeld {
		return zero, errAttachedRegistration
	}
	bound, err := readAttachedRegistrationDisk(currentStorage, sealed.Disk)
	if err != nil || bound != sealed.Disk {
		return zero, errAttachedRegistration
	}
	return sealed, nil
}

func readAttachedRegistrationDisk(storage object, planned cnpgRecoveryDiskBinding) (cnpgRecoveryDiskBinding, error) {
	const minimumUsableBytes = 56 * recoveryGiB
	disk, err := inactiveAdditionalRecoveryDisk(storage, planned, temporaryAttachedDiskName, temporaryAttachedRawID,
		minimumUsableBytes, attachedDeviceSizeBytes)
	if err != nil || planned.DiskUUID != "" {
		return disk, err
	}

	// A fresh disk must cover the 35 GiB copy and both reserves after ext4
	// initializes its inode tables and journal. The isolated test allocated
	// 850 MiB during full initialization. Keep a rounded-up allowance.
	const requiredBytes = (35+4+2)*recoveryGiB + (896 << 20)
	status := valueObject(storage, "status", "diskStatus", temporaryAttachedDiskName)
	maximum, _ := nativeObservationUint(status["storageMaximum"])
	available, _ := nativeObservationUint(status["storageAvailable"])
	if available <= maximum/4+requiredBytes {
		return cnpgRecoveryDiskBinding{}, errAttachedRegistration
	}
	return disk, nil
}

func (a temporaryV2Activation) requireAttachedRegistrationChange(ctx context.Context, record attachedRegistration,
	artifact string, media func(context.Context) (string, error)) error {
	partition, err := media(ctx)
	if err != nil || partition != record.PartitionUUID {
		return errAttachedRegistration
	}
	if err := a.requireSettledArchives(ctx, record.Disk); err != nil {
		return err
	}
	if _, err := a.c.confirmAttachedV2Release(ctx, artifact); err != nil {
		return err
	}
	return sourceCurrent(ctx, a.c.run, a.source)
}
