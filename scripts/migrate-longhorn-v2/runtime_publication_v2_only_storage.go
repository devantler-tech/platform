package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
)

type runtimeV2OnlyStorage struct {
	v1Setting, v2Setting                      object
	volumes, engines, replicas, managers, pvs []object
}

func (s runtimeV2OnlyStorage) epochWithIdleV1(allowV1 bool) (string, error) {
	const api = "longhorn.io/v1beta2"
	const namespace = "longhorn-system"
	var records []object
	v1Value := "false"
	if allowV1 && text(s.v1Setting, "value") == "true" {
		v1Value = "true"
	}
	for _, setting := range []struct {
		object      object
		name, value string
	}{
		{s.v1Setting, "v1-data-engine", v1Value},
		{s.v2Setting, "v2-data-engine", "true"},
	} {
		if !recoveredNativeObject(setting.object, api, "Setting", namespace) ||
			text(setting.object, "metadata", "name") != setting.name || text(setting.object, "value") != setting.value {
			return "", errRuntimePublication
		}
		records = append(records, runtimeInventoryProjection(runtimeInventoryQuery{api: api, kind: "Setting"}, setting.object))
	}
	volumes := make(map[string]bool, len(s.volumes))
	for _, group := range []struct {
		kind  string
		items []object
	}{{"Volume", s.volumes}, {"Engine", s.engines}, {"Replica", s.replicas}, {"InstanceManager", s.managers}} {
		if group.items == nil || !recoveredStorageInventory(group.items, api, group.kind, namespace) {
			return "", errRuntimePublication
		}
		for _, item := range group.items {
			engine := text(item, "spec", "dataEngine")
			idleV1 := group.kind == "InstanceManager" && engine == "v1" && v1Value == "true" && runtimeIdleV1Manager(item)
			if (engine != "v2" && !idleV1) || value(item, "metadata", "deletionTimestamp") != nil {
				return "", errRuntimePublication
			}
			if group.kind == "Volume" {
				volumes[text(item, "metadata", "name")] = true
			}
			record := runtimeInventoryProjection(runtimeInventoryQuery{api: api, kind: group.kind}, item)
			if group.kind == "InstanceManager" && engine == "v2" && !runtimeV2OnlyManagerProcesses(record, item) {
				return "", errRuntimePublication
			}
			records = append(records, record)
		}
	}
	if s.pvs == nil || !recoveredStorageInventory(s.pvs, "v1", "PersistentVolume", "") {
		return "", errRuntimePublication
	}
	for _, pv := range s.pvs {
		handle := text(pv, "spec", "csi", "volumeHandle")
		if text(pv, "spec", "csi", "driver") != "driver.longhorn.io" || !volumes[handle] ||
			value(pv, "spec", "iscsi") != nil || value(pv, "metadata", "deletionTimestamp") != nil {
			return "", errRuntimePublication
		}
		delete(volumes, handle)
		records = append(records, runtimeInventoryProjection(runtimeInventoryQuery{api: "v1", kind: "PersistentVolume"}, pv))
	}
	sort.Slice(records, func(i, j int) bool { return text(records[i], "identity") < text(records[j], "identity") })
	encoded, err := json.Marshal(records)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(encoded)), nil
}

func runtimeIdleV1Manager(manager object) bool {
	for _, field := range []string{"instances", "instanceEngines", "instanceReplicas", "instanceEngineFrontends", "instanceShards", "instanceShardGroups", "backingImages"} {
		if !absentOrEmptyMap(value(manager, "status", field)) {
			return false
		}
	}
	return text(manager, "status", "currentState") == "running" || text(manager, "status", "currentState") == "stopped"
}

// Existing instance managers report active processes independently of the
// volume, engine and replica CRs. Those processes must also be native V2.
func runtimeV2OnlyManagerProcesses(record, manager object) bool {
	for _, field := range []string{"instanceEngines", "instanceReplicas", "instanceEngineFrontends", "instanceShards", "instanceShardGroups"} {
		raw := value(manager, "status", field)
		if raw == nil {
			continue
		}
		processes, ok := raw.(object)
		if !ok {
			return false
		}
		engines := make(map[string]string, len(processes))
		for name, raw := range processes {
			process, ok := raw.(object)
			if !ok || text(process, "spec", "dataEngine") != "v2" {
				return false
			}
			engines[name] = "v2"
		}
		record[field] = engines
	}
	return true
}

type runtimeV2OnlyEpoch struct {
	Digest    string
	V1Enabled bool
}

func observeRuntimeV2OnlyEpoch(ctx context.Context, c client, source string, allowV1 bool) (runtimeV2OnlyEpoch, error) {
	var zero runtimeV2OnlyEpoch
	if c.context != "admin@prod" || c.run == nil || !commandContextActive(ctx) {
		return zero, errRuntimePublication
	}
	for range runtimeInventoryAttempts {
		if err := sourceCurrent(ctx, c.run, source); err != nil {
			return zero, err
		}
		before, err := readRuntimeV2OnlyStorage(ctx, c, allowV1)
		if err != nil {
			return zero, err
		}
		after, err := readRuntimeV2OnlyStorage(ctx, c, allowV1)
		if err != nil {
			return zero, err
		}
		if err := sourceCurrent(ctx, c.run, source); err != nil {
			return zero, err
		}
		if before == after && commandContextActive(ctx) {
			return after, nil
		}
	}
	return zero, errRuntimePublication
}

func readRuntimeV2OnlyStorage(ctx context.Context, c client, allowV1 bool) (runtimeV2OnlyEpoch, error) {
	var zero runtimeV2OnlyEpoch
	const namespace = "longhorn-system"
	v1, err := c.get(ctx, "settings.longhorn.io", namespace, "v1-data-engine", false)
	if err != nil {
		return zero, err
	}
	v2, err := c.get(ctx, "settings.longhorn.io", namespace, "v2-data-engine", false)
	if err != nil {
		return zero, err
	}
	estate := runtimeV2OnlyStorage{v1Setting: v1, v2Setting: v2}
	for _, query := range []struct {
		kind, namespace string
		items           *[]object
	}{
		{"volumes.longhorn.io", namespace, &estate.volumes},
		{"engines.longhorn.io", namespace, &estate.engines},
		{"replicas.longhorn.io", namespace, &estate.replicas},
		{"instancemanagers.longhorn.io", namespace, &estate.managers},
		{"persistentvolumes", "", &estate.pvs},
	} {
		*query.items, err = c.list(ctx, query.kind, query.namespace)
		if err != nil {
			return zero, err
		}
	}
	digest, err := estate.epochWithIdleV1(allowV1)
	return runtimeV2OnlyEpoch{Digest: digest, V1Enabled: text(estate.v1Setting, "value") == "true"}, err
}

func runtimeV2OnlyStorageReadCommand(ctx context.Context, input []byte, program string, args ...string) ([]byte, error) {
	if input != nil {
		return nil, errRuntimePublication
	}
	if program == "git" {
		return runtimeInventoryReadCommand(ctx, input, program, args...)
	}
	if program != "kubectl" || len(args) < 5 ||
		!slices.Equal(args[:3], []string{"--context=admin@prod", "--request-timeout=20s", "get"}) {
		return nil, errRuntimePublication
	}
	switch args[3] {
	case "settings.longhorn.io":
		if len(args) != 7 || (args[4] != "v1-data-engine" && args[4] != "v2-data-engine") ||
			!slices.Equal(args[5:], []string{"--output=json", "--namespace=longhorn-system"}) {
			return nil, errRuntimePublication
		}
	case "volumes.longhorn.io", "engines.longhorn.io", "replicas.longhorn.io", "instancemanagers.longhorn.io":
		if !slices.Equal(args[4:], []string{"--output=json", "--namespace=longhorn-system"}) {
			return nil, errRuntimePublication
		}
	case "persistentvolumes":
		if !slices.Equal(args[4:], []string{"--output=json"}) {
			return nil, errRuntimePublication
		}
	default:
		return nil, errRuntimePublication
	}
	return inventoryExecuteCommand(ctx, program, args...)
}
