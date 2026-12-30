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
	attachedDeviceSizeBytes   = attachedCapacityGB * recoveryGiB
)

var errAttachedCapacityPreparation = errors.New("temporary V2 disk preparation held; preserve the acquisition and preparation evidence")

func attachedPreparationIntentName(selection string) string {
	return "platform-longhorn-v2-prepare-attached-" + selection
}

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

// attachedPreparationRefusal names the check that refused. The phase is one of
// the fixed words above, so no server, disk or provider detail reaches the log.
func attachedPreparationRefusal(phase string, err error) error {
	return fmt.Errorf("%w: phase=%s", err, phase)
}

func (a temporaryV2Activation) prepareAttachedCapacity(ctx context.Context, transport http.RoundTripper,
	token, selection, artifact, observedDigest string, plan attachedRawDiskPlan) (receipt string, err error) {
	phase := "disk-observation"
	defer func() {
		if err != nil {
			receipt, err = "", attachedPreparationRefusal(phase, err)
		}
	}()
	before, err := a.observeTemporaryAttachedRawDisk(ctx, transport, token, selection, artifact, plan)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errAttachedCapacityPreparation, err)
	}
	phase = "disk-changed-since-observation"
	if before.Digest != observedDigest || before.SizeBytes != attachedDeviceSizeBytes {
		return "", errAttachedCapacityPreparation
	}
	phase = "acquisition-record"
	acquired, err := a.c.readAttachedCapacityIntent(ctx, before.Plan)
	if err != nil {
		return "", err
	}
	phase = "existing-preparation-record"
	name := attachedPreparationIntentName(selection)
	previous, err := a.c.get(ctx, "configmap", "longhorn-system", name, true)
	if err != nil || previous != nil {
		return "", errAttachedCapacityPreparation
	}
	phase = "volume-configuration"
	probe := temporaryPreparation{preparation: preparation{c: a.c}}
	configs, err := probe.readRetainedVolumeConfigs(ctx, before.Address)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errAttachedCapacityPreparation, err)
	}
	phase = "volume-configuration-missing"
	if configs["EPHEMERAL"] == nil || configs[temporaryRawID(selection)] == nil {
		return "", errAttachedCapacityPreparation
	}
	phase = "system-volumes"
	system, err := a.attachedSystemVolumes(ctx, before)
	if err != nil {
		return "", err
	}
	phase = "layout"
	layout, err := attachedPreparationLayoutDigest(configs, system)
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
			"acquisitionUID": text(acquired, "metadata", "uid"), "acquisitionRun": before.Plan.Run, "acquisitionSource": before.Plan.Source,
			"nodeUID": before.Plan.Temporary.NodeUID,
			"bootID":  before.Plan.Temporary.BootID, "volume": strconv.FormatInt(before.Plan.VolumeID, 10),
			"device": before.DevicePath, "selection": selection, "layout": layout},
	}
	phase = "record-creation"
	intent, err := a.c.create(ctx, a.source, payload)
	if err != nil {
		return "", errAttachedCapacityPreparation
	}
	phase = "final-checks"
	after, err := a.observeTemporaryAttachedRawDisk(ctx, transport, token, selection, artifact, plan)
	if err != nil || !recoveryJSONEqual(before, after) {
		return "", errAttachedCapacityPreparation
	}
	current, err := a.c.readAttachedCapacityIntent(ctx, after.Plan)
	if err != nil || benchmarkIdentity(current) != benchmarkIdentity(acquired) {
		return "", errAttachedCapacityPreparation
	}
	live, err := a.c.get(ctx, "configmap", "longhorn-system", name, false)
	ownership, ownerErr := decodeAttachedPreparation(live, selection)
	if err != nil || ownerErr != nil || ownership.Intent != benchmarkIdentity(intent) ||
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
	phase = "apply"
	apply, stop := context.WithTimeout(ctx, 30*time.Second)
	_, err = a.c.run(apply, nil, "talosctl", "--nodes="+after.Address, "patch", "machineconfig", "--mode=no-reboot",
		"--patch="+attachedEncryptedVolumePatch(selector))
	stop()
	if err != nil {
		return "", errAttachedCapacityPreparation
	}
	phase = "readback"
	return a.waitForPreparedAttachedVolume(ctx, transport, token, artifact, after, ownership)
}

func (a temporaryV2Activation) attachedSystemVolumes(ctx context.Context, observation attachedRawDiskObservation) (map[string]object, error) {
	binding := observation.Plan.Temporary
	node, err := a.c.get(ctx, "node", "", binding.Name, false)
	worker := journal{Target: binding.Name, NodeUID: binding.NodeUID, ProviderID: binding.ProviderID, MachineUUID: binding.MachineUUID}
	address, nodeErr := verifyNode(node, worker, true)
	if err != nil || nodeErr != nil || address != observation.Address || !recoveryAttachedNodeMatches(observation.Plan, node) {
		return nil, fmt.Errorf("%w: server identity", errAttachedCapacityPreparation)
	}
	if a.c.verifyHost(ctx, observation.Address, node) != nil {
		return nil, fmt.Errorf("%w: server hardware", errAttachedCapacityPreparation)
	}
	result := map[string]object{}
	for _, id := range []string{"STATE", "EPHEMERAL", temporaryRawID(binding.Selection)} {
		volume, err := a.c.talosVolume(ctx, observation.Address, id)
		refusal := ""
		switch {
		case err != nil:
			refusal = "unreadable"
		case text(volume, "spec", "phase") != "ready":
			refusal = "not ready"
		case !isolationUID.MatchString(strings.ToLower(text(volume, "spec", "partitionUUID"))):
			refusal = "no partition identity"
		case text(volume, "spec", "parentLocation") == "":
			refusal = "no parent disk"
		case text(volume, "spec", "parentLocation") == observation.DevicePath:
			refusal = "on the new disk"
		}
		if refusal != "" {
			return nil, fmt.Errorf("%w: volume %s %s", errAttachedCapacityPreparation, id, refusal)
		}
		result[id] = valueObject(volume, "spec")
	}
	factory := a.reader
	if factory == nil {
		factory = newInventoryReader
	}
	native, closeReader, err := factory(ctx, observation.Address)
	if err != nil || native == nil || closeReader == nil {
		return nil, fmt.Errorf("%w: boot reader", errAttachedCapacityPreparation)
	}
	boot, err := native.BootID(ctx)
	closeErr := closeReader()
	if err != nil || closeErr != nil || boot != binding.BootID || !commandContextActive(ctx) {
		return nil, fmt.Errorf("%w: boot identity", errAttachedCapacityPreparation)
	}
	return result, nil
}

func (a temporaryV2Activation) waitForPreparedAttachedVolume(ctx context.Context, transport http.RoundTripper,
	token, artifact string, observation attachedRawDiskObservation, ownership attachedPreparation) (string, error) {
	var receipt string
	err := waitReadyWithin(ctx, 2*time.Minute, func(ctx context.Context) error {
		media, err := a.observePreparedAttachedMedia(ctx, transport, token, *observation.Plan.Temporary, ownership)
		if err != nil {
			return errAttachedCapacityPreparation
		}
		if observation.Address != media.Observation.Address {
			return errReadinessTerminal
		}
		if _, err := a.c.confirmAttachedV2Release(ctx, artifact); err != nil || sourceCurrent(ctx, a.c.run, a.source) != nil {
			return errReadinessTerminal
		}
		currentIntent, err := a.c.get(ctx, "configmap", "longhorn-system", ownership.Intent.Name, false)
		currentOwnership, ownerErr := decodeAttachedPreparation(currentIntent, observation.Plan.Temporary.Selection)
		if err != nil || ownerErr != nil || currentOwnership != ownership {
			return errReadinessTerminal
		}
		verified, err := preparedAttachedVolumeDigest(media.Observation, ownership.Intent, media.Volume)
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

func attachedPreparationLayoutDigest(configs, system map[string]object) (string, error) {
	specs := make(map[string]object, len(configs))
	for id, config := range configs {
		spec := valueObject(config, "spec")
		if len(spec) == 0 {
			return "", errAttachedCapacityPreparation
		}
		specs[id] = spec
	}
	encoded, err := json.Marshal([]any{"attached-v2-existing-layout/v1", specs, system})
	if err != nil {
		return "", errAttachedCapacityPreparation
	}
	return fmt.Sprintf("%x", sha256.Sum256(encoded)), nil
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

// declaredAttachedDiskSelector is the selector in ksail.prod.yaml. It matches no disk, so
// Talos only opens the partition that carries this label. An update of the servers
// replaces the selector of the preparation with it; the callers check the disk itself.
const declaredAttachedDiskSelector = "false"

func matchesAttachedVolumeConfig(config object, selector string) bool {
	declared := text(config, "spec", "provisioning", "diskSelector", "match")
	if text(config, "metadata", "id") != temporaryAttachedRawID ||
		text(config, "metadata", "type") != "VolumeConfigs.block.talos.dev" ||
		text(config, "metadata", "namespace") != "runtime" || text(config, "metadata", "phase") != "running" ||
		declared != selector && declared != declaredAttachedDiskSelector ||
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
