package main

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	enableAttachedV2Capacity = "enable-attached-v2-capacity"
	attachedSchedulingOwner  = "storage.platform.devantler.tech/longhorn-v2-attached-scheduling"
)

var errAttachedScheduling = errors.New("temporary V2 disk scheduling held; verify the sealed disk and current recovery capacity")

func authorizeAttachedScheduling(getenv func(string) string) (string, string, error) {
	selection := getenv("LONGHORN_V2_NODE")
	confirmation := getenv("LONGHORN_V2_CONFIRM")
	fields := strings.Split(confirmation, ":")
	if getenv("LONGHORN_V2_OPERATION") != enableAttachedV2Capacity || getenv("LONGHORN_V2_DATABASE") != "" ||
		getenv("GITHUB_ACTOR") != "devantler" || attachedTemporaryPoolRole(selection) != "v1" ||
		len(fields) != 4 || fields[0] != enableAttachedV2Capacity || fields[1] != selection ||
		!validBenchmarkOwner(fields[2], fields[3]) || fields[2] == getenv("GITHUB_RUN_ID") {
		return "", "", errAttachedScheduling
	}
	if err := authorizeWorkflow(getenv, confirmation); err != nil {
		return "", "", err
	}
	return fields[2], fields[3], nil
}

func (a temporaryV2Activation) enableAttachedCapacity(ctx context.Context, transport http.RoundTripper,
	token, selection, artifact, registrationRun, registrationSource string) (bool, error) {
	if !validBenchmarkOwner(a.owner, a.source) || a.c.context != "admin@prod" {
		return false, errAttachedScheduling
	}
	receipt, record, err := a.c.readAttachedRegistration(ctx, selection, false)
	if err != nil || record.Run != registrationRun || record.Source != registrationSource || value(receipt, "immutable") != true {
		return false, errAttachedScheduling
	}
	qualified, err := a.observeRecoveryStorage(ctx, nil)
	if err != nil || qualified.Activation.UID != record.ActivationUID || !slices.Contains(qualified.Disks, record.Disk) {
		return false, errAttachedScheduling
	}
	snapshot := func(ctx context.Context) (inventory, error) {
		if err := verifyBudgetSettings(ctx, a.c); err != nil {
			return inventory{}, err
		}
		s, err := waitForRecoveryRuntime(ctx, func(ctx context.Context) (inventory, error) {
			return v2Environment(ctx, a.c, a.pools)
		})
		if err != nil || s.attached[record.Disk.Node] != record.Disk {
			return inventory{}, errAttachedScheduling
		}
		return s, nil
	}
	readiness := func(ctx context.Context, s inventory) (bool, error) {
		// Prefer the one requested disk. A second held disk may only count
		// in the prospective check if it was already sealed and qualified.
		projected, err := projectAttachedScheduling(s, record.Disk.Node, false)
		if err != nil {
			return false, err
		}
		firstErr := a.verifyRecoveryAllocation(ctx, corootClickHouseDataSize, projected, qualified.Disks)
		if firstErr == nil {
			return true, nil
		}
		if len(s.attached) < 2 {
			return false, firstErr
		}
		projected, err = projectAttachedScheduling(s, record.Disk.Node, true)
		if err != nil {
			return false, err
		}
		if err := a.verifyRecoveryAllocation(ctx, corootClickHouseDataSize, projected, qualified.Disks); err != nil {
			return false, errors.Join(errAttachedScheduling, err)
		}
		return false, nil
	}
	s, err := snapshot(ctx)
	if err != nil {
		return false, err
	}
	for _, attached := range s.attached {
		if err := a.verifyAttachedSchedulingProvider(ctx, transport, token, qualified, s, attached); err != nil {
			return false, err
		}
	}
	if _, err := readiness(ctx, s); err != nil {
		return false, err
	}
	if err := a.requireSettledArchives(ctx, record.Disk); err != nil {
		return false, err
	}
	if _, err := a.c.confirmAttachedV2Release(ctx, artifact); err != nil || sourceCurrent(ctx, a.c.run, a.source) != nil {
		return false, errAttachedScheduling
	}
	read := func(ctx context.Context) (object, reserveState, error) {
		current, latest, err := a.c.readAttachedRegistration(ctx, selection, false)
		if err != nil {
			return nil, reserveUnproven, err
		}
		if benchmarkIdentity(current) != benchmarkIdentity(receipt) || latest != record || value(current, "immutable") != true {
			return nil, reserveUnproven, errReadinessTerminal
		}
		node, err := a.c.get(ctx, "nodes.longhorn.io", "longhorn-system", record.Disk.Node, false)
		if err != nil {
			return nil, reserveUnproven, err
		}
		state := classifyAttachedRegistration(node, current, latest)
		if !state.sealed() || text(node, "status", "diskStatus", temporaryAttachedDiskName, "diskUUID") != record.Disk.DiskUUID {
			return nil, reserveUnproven, errReadinessTerminal
		}
		return node, state, nil
	}
	node, state, err := read(ctx)
	if err != nil {
		return false, err
	}
	nodes, err := indexed(s.storageNodes)
	if err != nil || !recoveryJSONEqual(value(node, "status"), value(nodes[record.Disk.Node], "status")) ||
		!recoveryJSONEqual(value(node, "spec"), value(nodes[record.Disk.Node], "spec")) {
		return false, errAttachedScheduling
	}
	if state == reserveEnabled {
		return readiness(ctx, s)
	}
	marker := a.owner + ":" + a.source
	ownerPath := "/metadata/annotations/" + strings.ReplaceAll(attachedSchedulingOwner, "/", "~1")
	path := "/spec/disks/" + temporaryAttachedDiskName + "/allowScheduling"
	rollback := func(cause error) error {
		return a.rollbackAttachedScheduling(ctx, read, marker, cause)
	}
	if err := a.c.patch(ctx, "nodes.longhorn.io", "longhorn-system", node,
		object{"op": "test", "path": path, "value": false},
		object{"op": "add", "path": ownerPath, "value": marker},
		object{"op": "replace", "path": path, "value": true}); err != nil {
		return false, rollback(err)
	}
	latest, err := snapshot(ctx)
	if err != nil {
		return false, rollback(err)
	}
	latestNodes, err := indexed(latest.storageNodes)
	if err != nil || value(latestNodes[record.Disk.Node], "spec", "disks", temporaryAttachedDiskName, "allowScheduling") != true ||
		text(latestNodes[record.Disk.Node], "metadata", "annotations", attachedSchedulingOwner) != marker {
		return false, rollback(errAttachedScheduling)
	}
	liveFits, err := readiness(ctx, latest)
	if err != nil {
		return false, rollback(err)
	}
	enabled, state, err := read(ctx)
	if err != nil || state != reserveEnabled || text(enabled, "metadata", "annotations", attachedSchedulingOwner) != marker {
		return false, rollback(errAttachedScheduling)
	}
	if _, err := a.c.confirmAttachedV2Release(ctx, artifact); err != nil || sourceCurrent(ctx, a.c.run, a.source) != nil {
		return false, rollback(errAttachedScheduling)
	}
	return liveFits, nil
}

func (a temporaryV2Activation) rollbackAttachedScheduling(ctx context.Context,
	read func(context.Context) (object, reserveState, error), marker string, cause error) error {
	undo, cancel := context.WithTimeout(context.WithoutCancel(ctx), 75*time.Second)
	defer cancel()
	ownerPath := "/metadata/annotations/" + strings.ReplaceAll(attachedSchedulingOwner, "/", "~1")
	path := "/spec/disks/" + temporaryAttachedDiskName + "/allowScheduling"
	err := waitReadyWithin(undo, time.Minute, func(ctx context.Context) error {
		current, state, err := read(ctx)
		if err != nil || state == reserveHeld {
			return err
		}
		if state != reserveEnabled || text(current, "metadata", "annotations", attachedSchedulingOwner) != marker {
			return errReadinessTerminal
		}
		if err := a.c.patch(ctx, "nodes.longhorn.io", "longhorn-system", current,
			object{"op": "test", "path": ownerPath, "value": marker},
			object{"op": "test", "path": path, "value": true},
			object{"op": "replace", "path": path, "value": false}); err != nil {
			return err
		}
		_, currentState, err := read(ctx)
		if err != nil || currentState != reserveHeld {
			return errAttachedScheduling
		}
		return nil
	})
	if err != nil {
		return errors.Join(cause, err, errors.New("scheduling rollback is unverified"))
	}
	return errors.Join(cause, errors.New("scheduling is disabled"))
}

func projectAttachedScheduling(s inventory, selected string, all bool) (inventory, error) {
	if s.attached[selected].DiskUUID == "" {
		return inventory{}, errAttachedScheduling
	}
	s.storageNodes = slices.Clone(s.storageNodes)
	selectedFound := false
	for i, node := range s.storageNodes {
		name := text(node, "metadata", "name")
		disk, present := s.attached[name]
		if !present || (!all && name != selected) {
			continue
		}
		spec := maps.Clone(valueObject(node, "spec"))
		disks := maps.Clone(valueObject(spec, "disks"))
		current := maps.Clone(valueObject(disks, temporaryAttachedDiskName))
		if !reviewedAttachedDisk(current) || text(node, "metadata", "uid") != disk.NodeUID ||
			text(node, "status", "diskStatus", temporaryAttachedDiskName, "diskUUID") != disk.DiskUUID {
			return inventory{}, errAttachedScheduling
		}
		current["allowScheduling"] = true
		disks[temporaryAttachedDiskName], spec["disks"] = current, disks
		next := maps.Clone(node)
		next["spec"] = spec
		s.storageNodes[i] = next
		selectedFound = selectedFound || name == selected
	}
	if !selectedFound {
		return inventory{}, errAttachedScheduling
	}
	return s, nil
}

func (a temporaryV2Activation) verifyAttachedSchedulingProvider(ctx context.Context, transport http.RoundTripper,
	token string, qualified cnpgStorageEnvironment, s inventory, disk cnpgRecoveryDiskBinding) error {
	binding := qualified.Targets[disk.Selection]
	receipt, record, err := a.c.readAttachedRegistration(ctx, disk.Selection, false)
	if err != nil || record.Disk != disk || record.ActivationUID != qualified.Activation.UID || value(receipt, "immutable") != true {
		return errAttachedScheduling
	}
	cm, err := a.c.get(ctx, "configmap", "longhorn-system", attachedPreparationIntentName(disk.Selection), false)
	prepare, errPrepare := decodeAttachedPreparation(cm, disk.Selection)
	server, valid := attachedVolumeProviderID(binding.ProviderID)
	if err != nil || errPrepare != nil || !valid || binding.NodeUID != prepare.NodeUID || binding.Name != disk.Node ||
		prepare.Intent.UID != record.PreparationUID {
		return errAttachedScheduling
	}
	nodes, err := indexed(s.nodes)
	if err != nil {
		return err
	}
	node := nodes[binding.Name]
	plan := attachedRawDiskPlan{VolumeID: prepare.VolumeID, ServerID: server, SizeGB: attachedCapacityGB,
		Run: prepare.AcquisitionRun, Source: prepare.AcquisitionSource, Temporary: &binding}
	handle := strconv.FormatInt(prepare.VolumeID, 10)
	provider, err := readOpenBaoProviderVolume(ctx, transport, token, handle)
	if err != nil {
		return err
	}
	if _, _, err := bindOwnedAttachedProviderVolume(plan, node, provider); err != nil {
		return err
	}
	_, err = a.c.readAttachedProviderSources(ctx, handle)
	return err
}
