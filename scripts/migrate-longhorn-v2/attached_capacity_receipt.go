package main

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"github.com/devantler-tech/platform/internal/longhorninventory"
)

// Two protected runs own an attachment. Registration can rebind both without
// trusting a device path, an unqualified disk number, or editable run output.
type attachedPreparation struct {
	Intent                  benchmarkResource
	Run, Source, Artifact   string
	AcquisitionUID          string
	AcquisitionRun          string
	AcquisitionSource       string
	NodeUID, BootID         string
	Observation, DevicePath string
	Layout                  string
	VolumeID                int64
}

func decodeAttachedPreparation(cm object, selection string) (attachedPreparation, error) {
	var zero attachedPreparation
	if attachedTemporaryPoolRole(selection) != "v1" ||
		!recoveredNativeObject(cm, "v1", "ConfigMap", "longhorn-system") ||
		text(cm, "metadata", "name") != attachedPreparationIntentName(selection) || value(cm, "immutable") != true {
		return zero, errAttachedCapacityPreparation
	}
	data := valueObject(cm, "data")
	id, validID := parseProviderVolumeHandle(text(data, "volume"))
	artifact, artifactPrefix := strings.CutPrefix(text(data, "artifact"), "sha256:")
	r := attachedPreparation{
		Intent: benchmarkIdentity(cm), Run: text(data, "run"), Source: text(data, "source"), Artifact: text(data, "artifact"),
		AcquisitionUID: text(data, "acquisitionUID"), AcquisitionRun: text(data, "acquisitionRun"),
		AcquisitionSource: text(data, "acquisitionSource"), NodeUID: text(data, "nodeUID"), BootID: text(data, "bootID"),
		Observation: text(data, "observation"), DevicePath: text(data, "device"), VolumeID: id, Layout: text(data, "layout"),
	}
	_, hasLayout := data["layout"]
	if (hasLayout && (len(data) != 13 || !retentionDigest.MatchString(r.Layout))) || (!hasLayout && len(data) != 12) ||
		text(data, "selection") != selection || !validID || !artifactPrefix || !retentionDigest.MatchString(artifact) ||
		!validBenchmarkOwner(r.Run, r.Source) || !validBenchmarkOwner(r.AcquisitionRun, r.AcquisitionSource) || r.Run == r.AcquisitionRun ||
		!isolationUID.MatchString(r.AcquisitionUID) || !isolationUID.MatchString(r.NodeUID) || !isolationUID.MatchString(r.BootID) ||
		!retentionDigest.MatchString(r.Observation) || !providerDiskPath.MatchString(r.DevicePath) {
		return zero, errAttachedCapacityPreparation
	}
	return r, nil
}

type preparedAttachedMedia struct {
	Observation attachedRawDiskObservation
	Volume      object
	Activation  string
}

// Prove the current prepared media from its acquisition and preparation
// receipts. The provider keeps ownership after Talos has encrypted the disk.
func (a temporaryV2Activation) observePreparedAttachedMedia(ctx context.Context, transport http.RoundTripper,
	token string, binding temporaryV2Binding, owner attachedPreparation) (preparedAttachedMedia, error) {
	var zero preparedAttachedMedia
	server, valid := attachedVolumeProviderID(binding.ProviderID)
	if !valid || binding.NodeUID != owner.NodeUID || binding.BootID != owner.BootID {
		return zero, errAttachedCapacityPreparation
	}
	plan := attachedRawDiskPlan{VolumeID: owner.VolumeID, ServerID: server, SizeGB: attachedCapacityGB,
		Run: owner.AcquisitionRun, Source: owner.AcquisitionSource, Temporary: &binding}
	acquired, err := a.c.readAttachedCapacityIntent(ctx, plan)
	if err != nil || text(acquired, "metadata", "uid") != owner.AcquisitionUID {
		return zero, errAttachedCapacityPreparation
	}
	node, err := a.c.get(ctx, "node", "", binding.Name, false)
	if err != nil {
		return zero, errAttachedCapacityPreparation
	}
	address, err := verifyNode(node, journal{Target: binding.Name, NodeUID: binding.NodeUID, ProviderID: binding.ProviderID,
		MachineUUID: binding.MachineUUID}, true)
	if err != nil {
		return zero, errAttachedCapacityPreparation
	}
	handle := strconv.FormatInt(plan.VolumeID, 10)
	provider, err := readOpenBaoProviderVolume(ctx, transport, token, handle)
	if err != nil {
		return zero, errAttachedCapacityPreparation
	}
	if _, _, err := bindOwnedAttachedProviderVolume(plan, node, provider); err != nil {
		return zero, errAttachedCapacityPreparation
	}
	devices, err := readProviderDevices(ctx, a.c, address)
	if err != nil || devices[handle] != owner.DevicePath {
		return zero, errAttachedCapacityPreparation
	}
	if _, err := a.c.readAttachedProviderSources(ctx, handle); err != nil {
		return zero, errAttachedCapacityPreparation
	}
	selector, err := attachedDiskSelector(plan.VolumeID)
	if err != nil {
		return zero, errAttachedCapacityPreparation
	}
	config, err := a.c.talosResource(ctx, address, "volumeconfig", temporaryAttachedRawID)
	if err != nil || !matchesAttachedVolumeConfig(config, selector) {
		return zero, errAttachedCapacityPreparation
	}
	observation := attachedRawDiskObservation{
		AttachedDiskReport: longhorninventory.AttachedDiskReport{Digest: owner.Observation, SizeBytes: attachedDeviceSizeBytes},
		Plan:               plan, Address: address, DevicePath: owner.DevicePath,
	}
	volume, err := a.c.talosVolume(ctx, address, temporaryAttachedRawID)
	if err != nil || !matchesPreparedAttachedVolume(volume, observation) {
		return zero, errAttachedCapacityPreparation
	}
	system, err := a.attachedSystemVolumes(ctx, observation)
	if err != nil {
		return zero, errAttachedCapacityPreparation
	}
	if owner.Layout != "" {
		probe := temporaryPreparation{preparation: preparation{c: a.c}}
		configs, err := probe.readVolumeConfigs(ctx, address, temporaryAttachedRawID)
		if err != nil || !matchesAttachedVolumeConfig(configs[temporaryAttachedRawID], selector) {
			return zero, errAttachedCapacityPreparation
		}
		delete(configs, temporaryAttachedRawID)
		layout, err := attachedPreparationLayoutDigest(configs, system)
		if err != nil || layout != owner.Layout {
			return zero, errAttachedCapacityPreparation
		}
	}
	return preparedAttachedMedia{Observation: observation, Volume: volume, Activation: text(acquired, "data", "activation")}, nil
}
