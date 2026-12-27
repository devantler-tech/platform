package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
)

type cnpgStorageEnvironment struct {
	Activation benchmarkResource
	Targets    map[string]temporaryV2Binding
	Disks      []cnpgRecoveryDiskBinding

	streamingRecovery *cnpgRecordedStreamingRecovery
}

// Confirm the archived identity against an already qualified live environment.
// The original pool bindings stay in place when proven capacity is added.
func recoveryStoragePreservesArchive(qualified, archived cnpgStorageEnvironment) bool {
	if recoveryJSONEqual(qualified, archived) {
		return true
	}
	if qualified.Activation != archived.Activation || !recoveryJSONEqual(qualified.Targets, archived.Targets) ||
		len(archived.Disks) < len(temporaryV2Selections) || len(qualified.Disks) < len(archived.Disks) ||
		len(qualified.Disks) > 2*len(temporaryV2Selections) {
		return false
	}
	for _, disk := range archived.Disks {
		if !slices.Contains(qualified.Disks, disk) {
			return false
		}
	}
	primaries := make(map[string]cnpgRecoveryDiskBinding)
	seenUUID := make(map[string]bool)
	seenLayout := make(map[[2]string]bool)
	for _, disk := range qualified.Disks {
		layout := [2]string{disk.Selection, disk.DiskName}
		if disk.DiskUUID == "" || seenUUID[disk.DiskUUID] || seenLayout[layout] {
			return false
		}
		seenUUID[disk.DiskUUID], seenLayout[layout] = true, true
		if disk.DiskName == "" {
			if !slices.Contains(temporaryV2Selections[:], disk.Selection) || !slices.Contains(archived.Disks, disk) {
				return false
			}
			primaries[disk.Selection] = disk
		}
	}
	if len(primaries) != len(temporaryV2Selections) {
		return false
	}
	for _, disk := range qualified.Disks {
		if disk.DiskName == "" {
			continue
		}
		if _, _, valid := recoveryAdditionalDiskLayout(disk); !valid || !recoveryDiskSharesDomain(disk, primaries[disk.Selection]) {
			return false
		}
	}
	return true
}

// recoveryStorage qualifies registered disks while healthy V2 volumes coexist with retained V1 data.
func (a temporaryV2Activation) recoveryStorage(ctx context.Context, source cnpgRecoverySource) (cnpgStorageEnvironment, error) {
	if !knownCNPGArchiveSource(source.Namespace, source.Cluster) {
		return cnpgStorageEnvironment{}, errors.New("database recovery source is unreviewed")
	}
	return a.recoveryClaimStorage(ctx, source.Size)
}

func (a temporaryV2Activation) recoveryClaimStorage(ctx context.Context, size string) (cnpgStorageEnvironment, error) {
	return a.observeRecoveryStorage(ctx, &size)
}

// A resume that consumes an already provisioned volume still needs the exact
// registered disks. Only a new allocation needs additional free capacity.
func (a temporaryV2Activation) observeRecoveryStorage(ctx context.Context, newClaimSize *string) (result cnpgStorageEnvironment, err error) {
	phase := "input"
	defer func() {
		if err != nil {
			result = cnpgStorageEnvironment{}
			err = fmt.Errorf("recovery storage held: phase=%s", phase)
		}
	}()
	refused := errors.New("registered recovery storage is incomplete or changed")
	if a.c.context != "admin@prod" || !commandContextActive(ctx) {
		return result, refused
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	phase = "current-source"
	if err = sourceCurrent(ctx, a.c.run, a.source); err != nil {
		return result, err
	}
	phase = "activation-receipt"
	cm, record, err := a.read(ctx)
	if err != nil || cm == nil || !record.Completed || record.OwnerRun == a.owner {
		return result, refused
	}
	raw, err := a.c.run(ctx, nil, "gh", "api", "repos/devantler-tech/platform/actions/runs/"+record.OwnerRun+"/attempts/1")
	var run object
	if err != nil || json.Unmarshal(raw, &run) != nil || text(run, "status") != "completed" || text(run, "conclusion") != "success" || text(run, "head_sha") != record.Source || text(run, "head_branch") != "main" || text(run, "event") != "workflow_dispatch" || value(run, "run_attempt") != float64(1) || text(run, "path") != ".github/workflows/prepare-longhorn-v2-node.yaml" {
		return result, refused
	}
	phase = "runtime"
	if err = verifyBudgetSettings(ctx, a.c); err != nil {
		return result, err
	}
	readRuntime := func(ctx context.Context) (inventory, error) {
		return v2Environment(ctx, a.c, a.pools)
	}
	s, err := waitForRecoveryRuntime(ctx, readRuntime)
	if err != nil {
		return result, err
	}
	nodes, err := indexed(s.nodes)
	if err != nil {
		return result, err
	}
	storage, err := indexed(s.storageNodes)
	if err != nil {
		return result, err
	}
	result.Activation, result.Targets = benchmarkIdentity(cm), map[string]temporaryV2Binding{}
	var additionalDisks []cnpgRecoveryDiskBinding
	phase = "native-disks"
	for _, selection := range temporaryV2Selections {
		name, _, e := resolveTemporaryAssignedTarget(selection, s.nodes, a.pools, recordedAssignment(record.Targets))
		if e != nil {
			return result, refused
		}
		node, lh := nodes[name], storage[name]
		additional := s.additionalRecoveryDisk(name)
		registered, e := temporaryRecoveryRegistrationState(lh, text(cm, "metadata", "uid"), selection, additional)
		if e != nil || !registered {
			return result, refused
		}
		role := text(node, "metadata", "labels", migrationPoolLabel)
		binding, e := a.readBinding(ctx, selection, node, lh, a.pools[role])
		if e != nil {
			return result, refused
		}
		expected := record.Targets[selection]
		binding, e = a.prepared(ctx, binding, expected)
		if e != nil || !expected.SameStorageIdentity(binding) {
			return result, refused
		}
		for _, r := range s.replicas {
			if text(r, "spec", "nodeID") == name && text(r, "spec", "dataEngine") != "v2" {
				return result, refused
			}
		}
		disk := value(lh, "status", "diskStatus", "longhorn-v2")
		d, ok := disk.(object)
		if !ok {
			return result, refused
		}
		result.Targets[selection] = binding
		result.Disks = append(result.Disks, cnpgRecoveryDiskBinding{Selection: selection, Node: name, NodeUID: binding.LonghornUID, DiskUUID: text(d, "diskUUID"), InstanceManager: text(d, "instanceManagerName")})
		if additional != nil {
			additionalDisks = append(additionalDisks, *additional)
		}
	}
	result.Disks = append(result.Disks, additionalDisks...)
	reserve := s.reserve
	attached := s.attached
	// The native reads may take time. Rebind the complete runtime and allocation
	// graph afterwards rather than charging capacity against the earlier snapshot.
	phase = "runtime-continuity"
	s, err = waitForRecoveryRuntime(ctx, readRuntime)
	if err != nil {
		return result, err
	}
	if !recoveryJSONEqual(reserve, s.reserve) || !recoveryJSONEqual(attached, s.attached) {
		return result, refused
	}
	nodes, err = indexed(s.nodes)
	if err != nil {
		return result, err
	}
	storage, err = indexed(s.storageNodes)
	if err != nil {
		return result, err
	}
	for _, binding := range result.Targets {
		node, lh := nodes[binding.Name], storage[binding.Name]
		registered, e := temporaryRecoveryRegistrationState(lh, result.Activation.UID, binding.Selection, s.additionalRecoveryDisk(binding.Name))
		if e != nil || !registered || text(node, "metadata", "uid") != binding.NodeUID || text(node, "spec", "providerID") != binding.ProviderID || text(node, "status", "nodeInfo", "systemUUID") != binding.MachineUUID || text(node, "status", "nodeInfo", "bootID") != binding.BootID || text(node, "status", "nodeInfo", "osImage") != binding.OSImage || text(lh, "metadata", "uid") != binding.LonghornUID || text(node, "metadata", "annotations", fenceAnnotation) != "" {
			return result, refused
		}
		for _, r := range s.replicas {
			if text(r, "spec", "nodeID") == binding.Name && text(r, "spec", "dataEngine") != "v2" {
				return result, refused
			}
		}
	}
	for _, disk := range result.Disks {
		diskName := disk.DiskName
		if diskName == "" {
			diskName = "longhorn-v2"
		}
		current := valueObject(storage[disk.Node], "status", "diskStatus", diskName)
		if disk.DiskUUID == "" || disk.InstanceManager == "" ||
			text(current, "diskUUID") != disk.DiskUUID || text(current, "instanceManagerName") != disk.InstanceManager {
			return result, refused
		}
	}
	if newClaimSize != nil {
		phase = "complete-allocations"
		if err = a.verifyRecoveryAllocation(ctx, *newClaimSize, s, result.Disks); err != nil {
			return result, err
		}
	}
	phase = "continuity"
	after, current, err := a.read(ctx)
	if err != nil || benchmarkIdentity(after) != result.Activation || text(after, "metadata", "resourceVersion") != text(cm, "metadata", "resourceVersion") || !recoveryJSONEqual(record, current) {
		return result, refused
	}
	if err = sourceCurrent(ctx, a.c.run, a.source); err != nil || !commandContextActive(ctx) {
		return result, refused
	}
	return result, nil
}

// A routine attach can span the volume, engine and replica reads. Retry only
// that class of refusal and return evidence solely from a full strict pass.
func waitForRecoveryRuntime(ctx context.Context, read func(context.Context) (inventory, error)) (inventory, error) {
	var readyInventory inventory
	err := waitReadyWithin(ctx, 75*time.Second, func(ctx context.Context) error {
		snapshot, err := read(ctx)
		if err == nil {
			readyInventory = snapshot
			return nil
		}
		var unsettled unsettledStorageState
		if errors.As(err, &unsettled) {
			return err
		}
		return errors.Join(errReadinessTerminal, err)
	})
	if err != nil {
		return inventory{}, err
	}
	return readyInventory, nil
}

func (a temporaryV2Activation) verifyRecoveryAllocation(ctx context.Context, size string, s inventory, disks []cnpgRecoveryDiskBinding) error {
	refused := errors.New("registered recovery storage allocation is incomplete")
	backing, err := a.c.list(ctx, "backingimages.longhorn.io", "longhorn-system")
	if err != nil {
		return err
	}
	dataSources, err := a.c.list(ctx, "backingimagedatasources.longhorn.io", "longhorn-system")
	if err != nil || len(dataSources) != 0 {
		return refused
	}
	shards, err := a.c.list(ctx, "shards.longhorn.io", "longhorn-system")
	if err != nil {
		return err
	}
	groups, err := a.c.list(ctx, "shardgroups.longhorn.io", "longhorn-system")
	if err != nil || len(groups) != 0 {
		return refused
	}
	return verifyRecoveryClaimCapacity(size, s.storageNodes, s.replicas, backing, shards, disks)
}
