package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	prepareAttachedV2Capacity = "prepare-attached-v2-capacity"
	attachedRawConfigName     = "longhorn-attached"
)

var errAttachedCapacityPreparation = errors.New("temporary V2 disk preparation held; preserve the acquisition and preparation evidence")

func authorizeAttachedCapacityPreparation(getenv func(string) string) (attachedRawDiskPlan, string, error) {
	var zero attachedRawDiskPlan
	selection := getenv("LONGHORN_V2_NODE")
	confirmation := getenv("LONGHORN_V2_CONFIRM")
	fields := strings.Split(confirmation, ":")
	if getenv("LONGHORN_V2_OPERATION") != prepareAttachedV2Capacity || getenv("LONGHORN_V2_DATABASE") != "" ||
		getenv("GITHUB_ACTOR") != "devantler" || attachedTemporaryPoolRole(selection) != "v1" ||
		len(fields) != 5 || fields[0] != prepareAttachedV2Capacity || fields[1] != selection ||
		!validBenchmarkOwner(fields[2], fields[3]) || fields[2] == getenv("GITHUB_RUN_ID") || !retentionDigest.MatchString(fields[4]) {
		return zero, "", errAttachedCapacityPreparation
	}
	if err := authorizeWorkflow(getenv, confirmation); err != nil {
		return zero, "", err
	}
	return attachedRawDiskPlan{Run: fields[2], Source: fields[3], SizeGB: attachedCapacityGB}, fields[4], nil
}

func attachedDiskSelector(volumeID int64) (string, error) {
	if volumeID < 1 || volumeID >= 1<<53 {
		return "", errAttachedCapacityPreparation
	}
	alias := providerDeviceLink + strconv.FormatInt(volumeID, 10)
	return fmt.Sprintf(`!system_disk && disk.transport == "virtio" && !disk.readonly && !disk.cdrom && disk.size == %du * GiB && %q in disk.symlinks`,
		attachedCapacityGB, alias), nil
}

func attachedEncryptedVolumePatch(selector string) string {
	return fmt.Sprintf(`apiVersion: v1alpha1
kind: RawVolumeConfig
name: %s
provisioning:
  diskSelector:
    match: %q
  minSize: %dGiB
  grow: false
encryption:
  provider: luks2
  keys:
    - nodeID: {}
      slot: 0
      lockToState: true
`, attachedRawConfigName, selector, attachedCapacityGB-1)
}

func (a temporaryV2Activation) prepareAttachedCapacity(ctx context.Context, transport http.RoundTripper,
	token, selection, artifact, observedDigest string, plan attachedRawDiskPlan) (string, error) {
	before, err := a.observeTemporaryAttachedRawDisk(ctx, transport, token, selection, artifact, plan)
	if err != nil || before.Digest != observedDigest || before.SizeBytes != uint64(attachedCapacityGB)*recoveryGiB {
		return "", errAttachedCapacityPreparation
	}
	acquired, err := a.c.readAttachedCapacityIntent(ctx, before.Plan)
	if err != nil {
		return "", err
	}
	name := "platform-longhorn-v2-prepare-attached-" + selection
	previous, err := a.c.get(ctx, "configmap", "longhorn-system", name, true)
	if err != nil || previous != nil {
		return "", errAttachedCapacityPreparation
	}
	probe := temporaryPreparation{preparation: preparation{c: a.c}}
	configs, err := probe.readRetainedVolumeConfigs(ctx, before.Address)
	if err != nil || configs["EPHEMERAL"] == nil || configs[temporaryRawID(selection)] == nil {
		return "", errAttachedCapacityPreparation
	}
	system, err := a.attachedSystemVolumes(ctx, before)
	if err != nil {
		return "", err
	}
	selector, err := attachedDiskSelector(before.Plan.VolumeID)
	if err != nil {
		return "", err
	}
	payload := object{"apiVersion": "v1", "kind": "ConfigMap", "immutable": true,
		"metadata": object{"name": name, "namespace": "longhorn-system"},
		"data": object{"run": a.owner, "source": a.source, "artifact": artifact, "observation": before.Digest,
			"acquisitionUID": text(acquired, "metadata", "uid"), "nodeUID": before.Plan.Temporary.NodeUID,
			"bootID": before.Plan.Temporary.BootID, "volume": strconv.FormatInt(before.Plan.VolumeID, 10),
			"device": before.DevicePath, "selection": selection},
	}
	intent, err := a.c.create(ctx, a.source, payload)
	if err != nil {
		return "", errAttachedCapacityPreparation
	}
	after, err := a.observeTemporaryAttachedRawDisk(ctx, transport, token, selection, artifact, plan)
	if err != nil || !recoveryJSONEqual(before, after) {
		return "", errAttachedCapacityPreparation
	}
	current, err := a.c.readAttachedCapacityIntent(ctx, after.Plan)
	if err != nil || benchmarkIdentity(current) != benchmarkIdentity(acquired) {
		return "", errAttachedCapacityPreparation
	}
	live, err := a.c.get(ctx, "configmap", "longhorn-system", name, false)
	if err != nil || !recoveredNativeObject(live, "v1", "ConfigMap", "longhorn-system") ||
		benchmarkIdentity(live) != benchmarkIdentity(intent) || value(live, "immutable") != true ||
		!recoveryJSONEqual(value(live, "data"), value(payload, "data")) {
		return "", errAttachedCapacityPreparation
	}
	currentConfigs, err := probe.readRetainedVolumeConfigs(ctx, after.Address)
	if err != nil || !sameAttachedPreparationVolumeConfigs(configs, currentConfigs) {
		return "", errAttachedCapacityPreparation
	}
	remaining, err := a.attachedSystemVolumes(ctx, after)
	if err != nil || !recoveryJSONEqual(system, remaining) {
		return "", errAttachedCapacityPreparation
	}
	if _, err := a.c.confirmAttachedV2Release(ctx, artifact); err != nil || sourceCurrent(ctx, a.c.run, a.source) != nil {
		return "", errAttachedCapacityPreparation
	}
	apply, stop := context.WithTimeout(ctx, 30*time.Second)
	_, err = a.c.run(apply, nil, "talosctl", "--nodes="+after.Address, "patch", "machineconfig", "--mode=no-reboot",
		"--patch="+attachedEncryptedVolumePatch(selector))
	stop()
	if err != nil {
		return "", errAttachedCapacityPreparation
	}
	return a.waitForPreparedAttachedVolume(ctx, transport, token, artifact, after, selector, configs, system, intent)
}

func (a temporaryV2Activation) attachedSystemVolumes(ctx context.Context, observation attachedRawDiskObservation) (map[string]object, error) {
	binding := observation.Plan.Temporary
	node, err := a.c.get(ctx, "node", "", binding.Name, false)
	worker := journal{Target: binding.Name, NodeUID: binding.NodeUID, ProviderID: binding.ProviderID, MachineUUID: binding.MachineUUID}
	address, nodeErr := verifyNode(node, worker, true)
	if err != nil || nodeErr != nil || address != observation.Address || !recoveryAttachedNodeMatches(observation.Plan, node) ||
		a.c.verifyHost(ctx, observation.Address, node) != nil {
		return nil, errAttachedCapacityPreparation
	}
	result := map[string]object{}
	for _, id := range []string{"STATE", "EPHEMERAL", temporaryRawID(binding.Selection)} {
		volume, err := a.c.talosVolume(ctx, observation.Address, id)
		if err != nil || text(volume, "spec", "phase") != "ready" ||
			!isolationUID.MatchString(strings.ToLower(text(volume, "spec", "partitionUUID"))) ||
			text(volume, "spec", "parentLocation") == "" || text(volume, "spec", "parentLocation") == observation.DevicePath {
			return nil, errAttachedCapacityPreparation
		}
		result[id] = valueObject(volume, "spec")
	}
	factory := a.reader
	if factory == nil {
		factory = newInventoryReader
	}
	native, closeReader, err := factory(ctx, observation.Address)
	if err != nil || native == nil || closeReader == nil {
		return nil, errAttachedCapacityPreparation
	}
	boot, err := native.BootID(ctx)
	closeErr := closeReader()
	if err != nil || closeErr != nil || boot != binding.BootID || !commandContextActive(ctx) {
		return nil, errAttachedCapacityPreparation
	}
	return result, nil
}

func (a temporaryV2Activation) waitForPreparedAttachedVolume(ctx context.Context, transport http.RoundTripper,
	token, artifact string, observation attachedRawDiskObservation, selector string, configs, system map[string]object, intent object) (string, error) {
	var receipt string
	probe := temporaryPreparation{preparation: preparation{c: a.c}}
	err := waitReadyWithin(ctx, 2*time.Minute, func(ctx context.Context) error {
		currentConfigs, err := probe.readVolumeConfigs(ctx, observation.Address, temporaryAttachedRawID)
		if err != nil || !matchesAttachedVolumeConfig(currentConfigs[temporaryAttachedRawID], selector) {
			return errAttachedCapacityPreparation
		}
		delete(currentConfigs, temporaryAttachedRawID)
		if !sameAttachedPreparationVolumeConfigs(configs, currentConfigs) {
			return errReadinessTerminal
		}
		volume, err := a.c.talosVolume(ctx, observation.Address, temporaryAttachedRawID)
		if err != nil || !matchesPreparedAttachedVolume(volume, observation) {
			return errAttachedCapacityPreparation
		}
		current, err := a.attachedSystemVolumes(ctx, observation)
		if err != nil || !recoveryJSONEqual(system, current) {
			return errReadinessTerminal
		}
		handle := strconv.FormatInt(observation.Plan.VolumeID, 10)
		node, err := a.c.get(ctx, "node", "", observation.Plan.Temporary.Name, false)
		if err != nil {
			return errAttachedCapacityPreparation
		}
		provider, err := readOpenBaoProviderVolume(ctx, transport, token, handle)
		if err != nil {
			return errAttachedCapacityPreparation
		}
		if _, _, err = bindOwnedAttachedProviderVolume(observation.Plan, node, provider); err != nil {
			return errReadinessTerminal
		}
		devices, err := readProviderDevices(ctx, a.c, observation.Address)
		if err != nil || devices[handle] != observation.DevicePath {
			return errReadinessTerminal
		}
		if _, err := a.c.readAttachedProviderSources(ctx, handle); err != nil {
			return errReadinessTerminal
		}
		if _, err := a.c.confirmAttachedV2Release(ctx, artifact); err != nil || sourceCurrent(ctx, a.c.run, a.source) != nil {
			return errReadinessTerminal
		}
		currentIntent, err := a.c.get(ctx, "configmap", "longhorn-system", text(intent, "metadata", "name"), false)
		if err != nil || benchmarkIdentity(currentIntent) != benchmarkIdentity(intent) ||
			value(currentIntent, "immutable") != true || !recoveryJSONEqual(value(currentIntent, "data"), value(intent, "data")) {
			return errReadinessTerminal
		}
		verified, err := preparedAttachedVolumeDigest(observation, benchmarkIdentity(intent), volume)
		if err != nil {
			return errReadinessTerminal
		}
		receipt = verified
		return nil
	})
	if err != nil {
		return "", err
	}
	return receipt, nil
}

func sameAttachedPreparationVolumeConfigs(before, after map[string]object) bool {
	if len(before) != len(after) {
		return false
	}
	for id, previous := range before {
		spec := valueObject(previous, "spec")
		if len(spec) == 0 || !recoveryJSONEqual(spec, valueObject(after[id], "spec")) {
			return false
		}
	}
	return true
}

func preparedAttachedVolumeDigest(observation attachedRawDiskObservation, intent benchmarkResource, volume object) (string, error) {
	binding := observation.Plan.Temporary
	if binding == nil || !isolationUID.MatchString(intent.UID) || !matchesPreparedAttachedVolume(volume, observation) {
		return "", errAttachedCapacityPreparation
	}
	encoded, err := json.Marshal([]any{"attached-v2-preparation/v1", intent, observation.Digest, observation.Plan.VolumeID,
		binding.NodeUID, binding.ProviderID, binding.BootID, observation.DevicePath, valueObject(volume, "spec")})
	if err != nil {
		return "", errAttachedCapacityPreparation
	}
	return fmt.Sprintf("%x", sha256.Sum256(encoded)), nil
}

func matchesAttachedVolumeConfig(config object, selector string) bool {
	if text(config, "metadata", "id") != temporaryAttachedRawID ||
		text(config, "metadata", "type") != "VolumeConfigs.block.talos.dev" ||
		text(config, "metadata", "namespace") != "runtime" || text(config, "metadata", "phase") != "running" ||
		text(config, "spec", "provisioning", "diskSelector", "match") != selector ||
		verifyStateLockedPartitionConfig(config) != nil {
		return false
	}
	spec := valueObject(config, "spec", "provisioning", "partitionSpec")
	return value(spec, "minSize") == float64((attachedCapacityGB-1)*recoveryGiB) &&
		(value(spec, "maxSize") == nil || value(spec, "maxSize") == float64(0)) && value(spec, "negativeMaxSize") != true
}

func matchesPreparedAttachedVolume(volume object, observation attachedRawDiskObservation) bool {
	keys, _ := value(volume, "spec", "configuredEncryptionKeys").([]any)
	size, valid := nativeObservationUint(value(volume, "spec", "size"))
	location, mapper := text(volume, "spec", "location"), text(volume, "spec", "mountLocation")
	suffix, onAttachedDisk := strings.CutPrefix(location, observation.DevicePath)
	partition, partitionErr := strconv.ParseUint(strings.TrimPrefix(suffix, "p"), 10, 32)
	return text(volume, "metadata", "id") == temporaryAttachedRawID &&
		text(volume, "metadata", "type") == "VolumeStatuses.block.talos.dev" &&
		text(volume, "metadata", "namespace") == "runtime" && text(volume, "metadata", "phase") == "running" &&
		text(volume, "spec", "phase") == "ready" && text(volume, "spec", "type") == "partition" &&
		text(volume, "spec", "parentLocation") == observation.DevicePath &&
		onAttachedDisk && partitionErr == nil && partition > 0 &&
		strings.HasPrefix(mapper, "/dev/dm-") &&
		text(volume, "spec", "encryptionProvider") == "luks2" && value(volume, "spec", "encryptionLockedToState") == true &&
		len(keys) == 1 && keys[0] == "nodeID" && isolationUID.MatchString(strings.ToLower(text(volume, "spec", "partitionUUID"))) &&
		valid && size >= (attachedCapacityGB-1)*recoveryGiB && size < observation.SizeBytes
}
