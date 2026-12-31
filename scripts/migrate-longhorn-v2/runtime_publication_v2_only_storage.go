package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
)

type runtimeV2OnlyStorage struct {
	v1Setting, v2Setting                      object
	volumes, engines, replicas, managers, pvs []object
	pods, claims, classes                     []object
	tickets, attachments                      []object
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
	if s.tickets == nil || !recoveredStorageInventory(s.tickets, api, "VolumeAttachment", namespace) ||
		s.attachments == nil || !recoveredStorageInventory(s.attachments, "storage.k8s.io/v1", "VolumeAttachment", "") {
		return "", errRuntimePublication
	}
	tickets := make(map[string]object, len(s.tickets))
	for _, ticket := range s.tickets {
		tickets[text(ticket, "metadata", "name")] = ticket
	}
	volumes := make(map[string]bool, len(s.volumes))
	managers := make(map[string]object, len(s.managers))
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
			if (engine != "v2" && !idleV1 && !s.stoppedV1(group.kind, item, tickets)) || value(item, "metadata", "deletionTimestamp") != nil {
				return "", errRuntimePublication
			}
			if group.kind == "Volume" {
				volumes[text(item, "metadata", "name")] = true
			}
			if group.kind == "InstanceManager" {
				managers[text(item, "metadata", "name")] = item
			}
			record := runtimeInventoryProjection(runtimeInventoryQuery{api: api, kind: group.kind}, item)
			if group.kind == "InstanceManager" && engine == "v2" && !runtimeV2OnlyManagerProcesses(record, item) {
				return "", errRuntimePublication
			}
			records = append(records, record)
		}
	}
	records, err := runtimeInstanceManagerPodRecords(records, s.pods, managers)
	if err != nil {
		return "", err
	}
	if s.pvs == nil || !recoveredStorageInventory(s.pvs, "v1", "PersistentVolume", "") {
		return "", errRuntimePublication
	}
	pvs := make(map[string]object, len(s.pvs))
	for _, pv := range s.pvs {
		handle := text(pv, "spec", "csi", "volumeHandle")
		driver := text(pv, "spec", "csi", "driver")
		if driver == "" || handle == "" || value(pv, "spec", "iscsi") != nil || value(pv, "metadata", "deletionTimestamp") != nil {
			return "", errRuntimePublication
		}
		// Another driver's volume never uses a Longhorn engine (#6009).
		if driver == "driver.longhorn.io" {
			if !volumes[handle] {
				return "", errRuntimePublication
			}
			delete(volumes, handle)
		}
		pvs[text(pv, "metadata", "name")] = pv
		records = append(records, runtimeInventoryProjection(runtimeInventoryQuery{api: "v1", kind: "PersistentVolume"}, pv))
	}
	records, err = runtimePersistentClaimRecords(records, s.claims, s.classes, pvs)
	if err != nil {
		return "", err
	}
	sort.Slice(records, func(i, j int) bool { return text(records[i], "identity") < text(records[j], "identity") })
	encoded, err := json.Marshal(records)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(encoded)), nil
}

// Runtime can outlive its Longhorn CR. Identify manager Pods from any native
// marker before requiring the exact owner, placement and launch mode.
func runtimeInstanceManagerPodRecords(records, pods []object, managers map[string]object) ([]object, error) {
	const api = "longhorn.io/v1beta2"
	if pods == nil || !recoveredStorageInventory(pods, "v1", "Pod", "longhorn-system") {
		return nil, errRuntimePublication
	}
	for _, pod := range pods {
		name := text(pod, "metadata", "name")
		manager := managers[name]
		label := text(pod, "metadata", "labels", "longhorn.io/data-engine")
		owners, _ := value(pod, "metadata", "ownerReferences").([]any)
		isManager := manager != nil || strings.HasPrefix(name, "instance-manager-") ||
			text(pod, "metadata", "labels", "longhorn.io/component") == "instance-manager"
		for _, raw := range owners {
			owner, _ := raw.(object)
			isManager = isManager || text(owner, "kind") == "InstanceManager"
		}
		if !isManager {
			continue
		}
		engine := text(manager, "spec", "dataEngine")
		node := text(manager, "spec", "nodeID")
		if manager == nil || label != engine || node == "" || text(pod, "spec", "nodeName") != node ||
			value(pod, "metadata", "deletionTimestamp") != nil || len(owners) != 1 {
			return nil, errRuntimePublication
		}
		owner, _ := owners[0].(object)
		if text(owner, "apiVersion") != api || text(owner, "kind") != "InstanceManager" ||
			text(owner, "name") != name || text(owner, "uid") != text(manager, "metadata", "uid") ||
			value(owner, "controller") != true || !runtimeInstanceManagerLaunch(pod, text(manager, "spec", "image"), engine) {
			return nil, errRuntimePublication
		}
		record := runtimeInventoryProjection(runtimeInventoryQuery{api: "v1", kind: "Pod"}, pod)
		record["dataEngine"] = engine
		records = append(records, record)
	}
	return records, nil
}

func runtimeInstanceManagerLaunch(pod object, image, engine string) bool {
	containers, _ := value(pod, "spec", "containers").([]any)
	if len(containers) != 1 || image == "" ||
		!runtimeEmptyPodList(value(pod, "spec", "initContainers")) ||
		!runtimeEmptyPodList(value(pod, "spec", "ephemeralContainers")) {
		return false
	}
	container, _ := containers[0].(object)
	args, _ := value(container, "args").([]any)
	command := "start-spdk-tgt"
	if engine == "v1" {
		command = "instance-manager"
	}
	if text(container, "name") != "instance-manager" || text(container, "image") != image ||
		!runtimeEmptyPodList(value(container, "command")) || !runtimeEmptyPodList(value(container, "envFrom")) ||
		len(args) == 0 || args[0] != command {
		return false
	}
	env, _ := value(container, "env").([]any)
	modes := 0
	for _, raw := range env {
		entry, _ := raw.(object)
		if text(entry, "name") == "DATA_ENGINE" {
			if text(entry, "value") != engine || value(entry, "valueFrom") != nil {
				return false
			}
			modes++
		}
	}
	return modes == 1
}

func runtimeEmptyPodList(raw any) bool {
	list, ok := raw.([]any)
	return raw == nil || (ok && len(list) == 0)
}

func runtimePersistentClaimRecords(records, claims, classes []object, pvs map[string]object) ([]object, error) {
	const classAPI = "storage.k8s.io/v1"
	if claims == nil || classes == nil || !recoveredStorageInventory(classes, classAPI, "StorageClass", "") {
		return nil, errRuntimePublication
	}
	byClass := make(map[string]object, len(classes))
	for _, class := range classes {
		if value(class, "metadata", "deletionTimestamp") != nil || text(class, "provisioner") == "" {
			return nil, errRuntimePublication
		}
		byClass[text(class, "metadata", "name")] = class
		record := runtimeInventoryProjection(runtimeInventoryQuery{api: classAPI, kind: "StorageClass"}, class)
		record["provisioner"], record["dataEngine"] = text(class, "provisioner"), text(class, "parameters", "dataEngine")
		records = append(records, record)
	}
	uids := make(map[string]bool, len(claims))
	names := make(map[string]bool, len(claims))
	for _, claim := range claims {
		namespace, name := text(claim, "metadata", "namespace"), text(claim, "metadata", "name")
		uid := text(claim, "metadata", "uid")
		key := namespace + "/" + name
		if namespace == "" || !kubeName.MatchString(namespace) || !recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", namespace) ||
			uids[uid] || names[key] || !runtimeV2Claim(claim, byClass, pvs) {
			return nil, errRuntimePublication
		}
		uids[uid], names[key] = true, true
		records = append(records, runtimeInventoryProjection(runtimeInventoryQuery{api: "v1", kind: "PersistentVolumeClaim"}, claim))
	}
	return records, nil
}

func runtimeV2Claim(claim object, classes, pvs map[string]object) bool {
	const provisioner = "driver.longhorn.io"
	className := text(claim, "spec", "storageClassName")
	legacyClass := text(claim, "metadata", "annotations", "volume.beta.kubernetes.io/storage-class")
	if className == "" {
		className = legacyClass
	}
	class := classes[className]
	if text(class, "provisioner") == "" || (legacyClass != "" && legacyClass != className) {
		return false
	}
	owner := text(class, "provisioner")
	for _, annotation := range []string{"volume.kubernetes.io/storage-provisioner", "volume.beta.kubernetes.io/storage-provisioner"} {
		if driver := text(claim, "metadata", "annotations", annotation); driver != "" && driver != owner {
			return false
		}
	}
	volume := text(claim, "spec", "volumeName")
	switch text(claim, "status", "phase") {
	case "Pending":
		return volume == "" && (owner != provisioner || text(class, "parameters", "dataEngine") == "v2")
	case "Bound":
		ref := valueObject(pvs[volume], "spec", "claimRef")
		return ref != nil && text(pvs[volume], "spec", "csi", "driver") == owner && text(ref, "namespace") == text(claim, "metadata", "namespace") &&
			text(ref, "name") == text(claim, "metadata", "name") && text(ref, "uid") == text(claim, "metadata", "uid")
	default:
		return false
	}
}

// Originals kept as the way back stay on V1 disks. They need no V1 engine as
// long as nothing attaches them, so only stopped, unassigned records qualify.
func (s runtimeV2OnlyStorage) stoppedV1(kind string, item object, tickets map[string]object) bool {
	if text(item, "spec", "dataEngine") != "v1" {
		return false
	}
	switch kind {
	case "Volume":
		name := text(item, "metadata", "name")
		expansion := value(item, "status", "expansionRequired")
		return idleDetachedV1Backend(item, tickets[name], s.attachments, name) &&
			absentOrEmptyString(value(item, "spec", "migrationNodeID")) && (expansion == nil || expansion == false)
	case "Engine":
		return runtimeStoppedV1Instance(item) && text(item, "spec", "nodeID") == ""
	case "Replica":
		return runtimeStoppedV1Instance(item)
	default:
		return false
	}
}

func runtimeStoppedV1Instance(item object) bool {
	return text(item, "spec", "desireState") == "stopped" && text(item, "status", "currentState") == "stopped" &&
		text(item, "status", "instanceManagerName") == ""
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
	V1Records int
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

// v1Records counts what does not name V2, whether it runs or not.
func (s runtimeV2OnlyStorage) v1Records() int {
	count := 0
	for _, items := range [][]object{s.volumes, s.engines, s.replicas, s.managers} {
		for _, item := range items {
			if text(item, "spec", "dataEngine") != "v2" {
				count++
			}
		}
	}
	return count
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
		{"pods", namespace, &estate.pods},
		{"persistentvolumes", "", &estate.pvs},
		{"persistentvolumeclaims", "*", &estate.claims},
		{"storageclasses", "", &estate.classes},
		{"volumeattachments.longhorn.io", namespace, &estate.tickets},
		{"volumeattachments.storage.k8s.io", "", &estate.attachments},
	} {
		*query.items, err = c.list(ctx, query.kind, query.namespace)
		if err != nil {
			return zero, err
		}
	}
	digest, err := estate.epochWithIdleV1(allowV1)
	return runtimeV2OnlyEpoch{
		Digest: digest, V1Enabled: text(estate.v1Setting, "value") == "true", V1Records: estate.v1Records(),
	}, err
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
	case "volumes.longhorn.io", "engines.longhorn.io", "replicas.longhorn.io", "instancemanagers.longhorn.io", "pods", "volumeattachments.longhorn.io":
		if !slices.Equal(args[4:], []string{"--output=json", "--namespace=longhorn-system"}) {
			return nil, errRuntimePublication
		}
	case "persistentvolumes", "storageclasses", "volumeattachments.storage.k8s.io":
		if !slices.Equal(args[4:], []string{"--output=json"}) {
			return nil, errRuntimePublication
		}
	case "persistentvolumeclaims":
		if !slices.Equal(args[4:], []string{"--output=json", "--all-namespaces"}) {
			return nil, errRuntimePublication
		}
	default:
		return nil, errRuntimePublication
	}
	return inventoryExecuteCommand(ctx, program, args...)
}
