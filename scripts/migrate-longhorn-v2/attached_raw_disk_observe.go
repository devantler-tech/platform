package main

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/devantler-tech/platform/internal/longhorninventory"
)

type nativeAttachedDiskReader interface {
	ListAttachedDisk(context.Context, string, []string, uint64) (longhorninventory.AttachedDiskReport, longhorninventory.AttachedDiskIdentity, error)
}

type attachedRawDiskObservation struct {
	longhorninventory.AttachedDiskReport
	Plan                attachedRawDiskPlan
	Address, DevicePath string
}

// observeTemporaryAttachedRawDisk derives the host from the accepted recovery
// pool. Repeat the native pool verification before returning the disk receipt.
func (a temporaryV2Activation) observeTemporaryAttachedRawDisk(ctx context.Context, transport http.RoundTripper,
	token, selection, digest string, plan attachedRawDiskPlan) (attachedRawDiskObservation, error) {
	var zero attachedRawDiskObservation
	if attachedTemporaryPoolRole(selection) != "v1" || plan.Temporary != nil || plan.ServerID != 0 || plan.VolumeID != 0 ||
		!validBenchmarkOwner(plan.Run, plan.Source) || !validBenchmarkOwner(a.owner, a.source) || plan.Run == a.owner {
		return zero, errAttachedRawDisk
	}
	release, err := a.c.confirmAttachedV2Release(ctx, digest)
	if err != nil {
		return zero, err
	}
	storage, err := a.observeRecoveryStorage(ctx, nil)
	if err != nil {
		return zero, err
	}
	binding, present := storage.Targets[selection]
	if !present || binding.Selection != selection {
		return zero, errAttachedRawDisk
	}
	server, valid := attachedVolumeProviderID(binding.ProviderID)
	if !valid {
		return zero, errAttachedRawDisk
	}
	plan.ServerID = server
	plan.VolumeID, err = readOwnedAttachedVolume(ctx, transport, token, plan)
	if err != nil {
		return zero, err
	}
	plan.Temporary = &binding
	report, err := observeOwnedAttachedRawDisk(ctx, a.c, a.reader, transport, token, a.source, binding.Name, plan)
	if err != nil {
		return zero, err
	}
	current, err := a.observeRecoveryStorage(ctx, nil)
	if err != nil || !recoveryJSONEqual(storage, current) {
		return zero, errAttachedRawDisk
	}
	after, err := readOwnedAttachedVolume(ctx, transport, token, plan)
	if err != nil || after != plan.VolumeID || sourceCurrent(ctx, a.c.run, a.source) != nil {
		return zero, errAttachedRawDisk
	}
	latest, err := a.c.confirmAttachedV2Release(ctx, digest)
	if err != nil || release != latest {
		return zero, errAttachedRawDisk
	}
	return report, nil
}

func observeOwnedAttachedRawDisk(ctx context.Context, c client, factory inventoryReaderFactory, transport http.RoundTripper,
	token, source, worker string, plan attachedRawDiskPlan) (observation attachedRawDiskObservation, err error) {
	var zero attachedRawDiskObservation
	validWorker := inventoryTarget.MatchString(worker)
	if plan.Temporary != nil {
		validWorker = inventoryTemporaryNode.MatchString(worker) && plan.Temporary.Name == worker &&
			attachedTemporaryPoolRole(plan.Temporary.Selection) != ""
	}
	if c.context != "admin@prod" || !validWorker ||
		!validBenchmarkOwner(plan.Run, plan.Source) || sourceCurrent(ctx, c.run, source) != nil {
		return zero, errAttachedRawDisk
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	run, err := readFinishedMigrationRunAttempt(ctx, c, plan.Run, plan.Source, true)
	if err != nil || (run.Conclusion != "success" && !c.attachedCapacityInterruptedOwner(ctx, run, plan)) {
		return zero, errAttachedRawDisk
	}
	node, err := c.get(ctx, "node", "", worker, false)
	if err != nil || text(node, "metadata", "name") != worker || !recoveryAttachedNodeMatches(plan, node) {
		return zero, errAttachedRawDisk
	}
	serverID, valid := attachedVolumeProviderID(text(node, "spec", "providerID"))
	if !valid || plan.ServerID != 0 && plan.ServerID != serverID {
		return zero, errAttachedRawDisk
	}
	plan.ServerID = serverID
	binding := journal{Target: worker, NodeUID: text(node, "metadata", "uid"), ProviderID: text(node, "spec", "providerID"),
		MachineUUID: text(node, "status", "nodeInfo", "systemUUID")}
	address, err := verifyNode(node, binding, true)
	if err != nil || c.verifyHost(ctx, address, node) != nil {
		return zero, errAttachedRawDisk
	}
	handle := strconv.FormatInt(plan.VolumeID, 10)
	before, err := c.readAttachedProviderSources(ctx, handle)
	if err != nil {
		return zero, err
	}
	raw, err := readOpenBaoProviderVolume(ctx, transport, token, handle)
	if err != nil {
		return zero, errAttachedRawDisk
	}
	path, boot, err := bindOwnedAttachedProviderVolume(plan, node, raw)
	if err != nil {
		return zero, err
	}
	if factory == nil {
		factory = newInventoryReader
	}
	base, closeReader, err := factory(ctx, address)
	if err != nil || base == nil || closeReader == nil {
		return zero, errAttachedRawDisk
	}
	defer func() {
		if closeReader() != nil || !commandContextActive(ctx) {
			observation, err = zero, errAttachedRawDisk
		}
	}()
	reader, ok := base.(nativeAttachedDiskReader)
	if !ok {
		return zero, errAttachedRawDisk
	}
	minimum := uint64(plan.SizeGB) * 1_000_000_000
	report, identity, err := reader.ListAttachedDisk(ctx, handle, before, minimum)
	if err != nil || identity.BootID != boot || !retentionDigest.MatchString(report.Digest) ||
		report.SizeBytes < minimum || report.SizeBytes > uint64(plan.SizeGB)<<30 ||
		!providerDiskPath.MatchString(identity.DevPath) {
		return zero, errAttachedRawDisk
	}
	current, err := c.get(ctx, "node", "", worker, false)
	if err != nil {
		return zero, errAttachedRawDisk
	}
	nextAddress, err := verifyNode(current, binding, true)
	if err != nil || nextAddress != address || c.verifyHost(ctx, nextAddress, current) != nil {
		return zero, errAttachedRawDisk
	}
	raw, err = readOpenBaoProviderVolume(ctx, transport, token, handle)
	if err != nil {
		return zero, errAttachedRawDisk
	}
	nextPath, nextBoot, err := bindOwnedAttachedProviderVolume(plan, current, raw)
	if err != nil || path != nextPath || boot != nextBoot {
		return zero, errAttachedRawDisk
	}
	after, err := c.readAttachedProviderSources(ctx, handle)
	if err != nil || !slices.Equal(before, after) {
		return zero, errAttachedRawDisk
	}
	// An unchanged boot does not prove that the device and its holders stayed
	// unchanged while the provider and Kubernetes reports were refreshed.
	finalReport, finalIdentity, err := reader.ListAttachedDisk(ctx, handle, after, minimum)
	if err != nil || finalReport != report || finalIdentity != identity {
		return zero, errAttachedRawDisk
	}
	// Kubernetes can briefly report the previous boot after Talos has restarted.
	finalBoot, err := base.BootID(ctx)
	if err != nil || finalBoot != boot || sourceCurrent(ctx, c.run, source) != nil {
		return zero, errAttachedRawDisk
	}
	return attachedRawDiskObservation{AttachedDiskReport: report, Plan: plan, Address: address, DevicePath: identity.DevPath}, nil
}

func (c client) readAttachedProviderSources(ctx context.Context, candidate string) ([]string, error) {
	if _, valid := parseProviderVolumeHandle(candidate); !valid {
		return nil, errAttachedRawDisk
	}
	data, err := c.kubectl(ctx, nil, "get", "--raw=/api/v1/persistentvolumes")
	if err != nil {
		return nil, errAttachedRawDisk
	}
	pvs, err := decodeInventoryCollection(data, "v1", "PersistentVolumeList")
	if err != nil {
		return nil, errAttachedRawDisk
	}
	sources := []string{}
	unique := map[string]bool{}
	for _, pv := range pvs {
		name := text(pv, "metadata", "name")
		if len(name) > 253 || !kubeName.MatchString(name) || !isolationUID.MatchString(text(pv, "metadata", "uid")) ||
			!absentOrEmptyString(value(pv, "metadata", "namespace")) {
			return nil, errAttachedRawDisk
		}
		if text(pv, "spec", "csi", "driver") != "csi.hetzner.cloud" {
			continue
		}
		handle := text(pv, "spec", "csi", "volumeHandle")
		if _, ok := parseProviderVolumeHandle(handle); !ok || handle == candidate || unique[handle] {
			return nil, errAttachedRawDisk
		}
		unique[handle] = true
		sources = append(sources, handle)
	}
	slices.Sort(sources)
	return sources, nil
}
