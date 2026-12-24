package main

import (
	"errors"
	"time"
)

type object = map[string]any

type inventory struct {
	nodes, storageNodes, volumes, replicas, engines, pods, orphans []object
	reserve                                                        *cnpgRecoveryDiskBinding
	attached                                                       map[string]cnpgRecoveryDiskBinding
}

func (s inventory) additionalRecoveryDisk(node string) *cnpgRecoveryDiskBinding {
	if s.reserve != nil && s.reserve.Node == node {
		return s.reserve
	}
	if attached, found := s.attached[node]; found {
		return &attached
	}
	return nil
}

func value(o object, path ...string) any {
	var v any = o
	for _, p := range path {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[p]
	}
	return v
}

func text(o object, path ...string) string {
	s, _ := value(o, path...).(string)
	return s
}

func ready(o object) bool {
	conditions, _ := value(o, "conditions").([]any)
	for _, c := range conditions {
		m, ok := c.(map[string]any)
		if ok && text(m, "type") == "Ready" && text(m, "status") == "True" {
			return true
		}
	}
	return false
}

func indexed(objects []object) (map[string]object, error) {
	result := map[string]object{}
	for _, o := range objects {
		name := text(o, "metadata", "name")
		if name == "" || text(o, "metadata", "uid") == "" || value(o, "metadata", "deletionTimestamp") != nil || result[name] != nil {
			return nil, errors.New("resource identity is incomplete, duplicated or terminating")
		}
		result[name] = o
	}
	return result, nil
}

func diskReady(n, replica object) bool {
	status, ok := value(n, "status").(map[string]any)
	if !ok || !ready(status) {
		return false
	}
	disks, _ := value(n, "spec", "disks").(map[string]any)
	statuses, _ := value(n, "status", "diskStatus").(map[string]any)
	for name, candidate := range statuses {
		diskStatus, ok := candidate.(map[string]any)
		disk, specOK := disks[name].(map[string]any)
		if ok && specOK && text(diskStatus, "diskUUID") == text(replica, "spec", "diskID") && text(diskStatus, "diskUUID") != "" &&
			text(disk, "path") == text(replica, "spec", "diskPath") && text(disk, "path") != "" && ready(diskStatus) {
			return true
		}
	}
	return false
}

// A successful drain alone cannot authorize wiping storage: Longhorn replicas
// can remain on an empty node, and a stopped retained volume has no running
// engine to report redundancy. Verify every volume against the actual replica,
// node and disk identities. Call again immediately before the reset request.
func verifyEvacuated(target string, s inventory) error {
	return verifyEvacuatedWith(target, s, verifyRedundancy)
}

// verifyEvacuatedWith applies the same evacuation proof with a caller-chosen
// redundancy rule; only a lost-member replacement chooses another rule.
func verifyEvacuatedWith(target string, s inventory, redundancy func(inventory) error) error {
	if target == "" || len(s.volumes) == 0 {
		return errors.New("target and complete volume inventory are required")
	}
	nodes, err := indexed(s.nodes)
	if err != nil || nodes[target] == nil {
		return errors.New("kubernetes node inventory is incomplete")
	}
	if _, err = indexed(s.orphans); err != nil {
		return err
	}
	for _, orphan := range s.orphans {
		if node := text(orphan, "spec", "nodeID"); node == "" || node == target {
			return errors.New("unregistered Longhorn data needs a recovery decision before resetting this worker")
		}
	}
	for _, r := range s.replicas {
		if text(r, "spec", "nodeID") == target {
			return errors.New("replica still references the reset target")
		}
	}
	for _, e := range s.engines {
		if text(e, "spec", "nodeID") == target && text(e, "status", "currentState") != "stopped" {
			return errors.New("engine still references the reset target")
		}
	}
	for _, p := range s.pods {
		phase := text(p, "status", "phase")
		if text(p, "spec", "nodeName") != target || phase == "Succeeded" || phase == "Failed" {
			continue
		}
		volumes, _ := value(p, "spec", "volumes").([]any)
		for _, raw := range volumes {
			v, ok := raw.(map[string]any)
			if ok && value(v, "persistentVolumeClaim") != nil {
				return errors.New("claim consumer remains on the reset target")
			}
		}
	}
	return redundancy(s)
}

func verifyRedundancy(s inventory) error {
	return verifyHealthyCopies(s, 3, "")
}

// verifyHealthyCopies preserves the normal three-copy floor. Its only other
// profile proves two copies outside the single rebooted worker before returning
// that verified host to scheduling; it never establishes maintenance completion.
func verifyHealthyCopies(s inventory, required int, excludedNode string) error {
	return verifyStorageCopies(s, required, excludedNode, false)
}

var errHostStorageTransition = errors.New("post-drain volume attachment is still settling")

// unsettledStorageState preserves the strict refusal while permitting a
// caller that only reads storage to take a fresh, complete snapshot.
type unsettledStorageState string

func (e unsettledStorageState) Error() string { return string(e) }

// verifyHostDrainRedundancy distinguishes an ordinary attachment transition
// from failed evidence without allowing that transition to satisfy readiness.
func verifyHostDrainRedundancy(s inventory) error {
	return verifyStorageCopies(s, 3, "", true)
}

// transitionalInstanceState accepts only known startup/shutdown states while
// preserving existing healthy-copy evidence; error and unknown remain failures.
func transitionalInstanceState(state string) bool {
	return state == "running" || state == "stopped" || state == "starting" || state == "stopping"
}

// verifyStorageCopies checks every volume before reporting a retryable drain
// transition. Transitional volumes still need three distinct healthy recorded
// copies on ready disks, known engine/replica states, and no failed replica mode.
// Final readiness always uses the stable-state profile through verifyHealthyCopies.
func verifyStorageCopies(s inventory, required int, excludedNode string, draining bool) error {
	fullRedundancy := required == 3 && excludedNode == ""
	returningHost := required == 2 && inventoryTarget.MatchString(excludedNode)
	if !fullRedundancy && !returningHost || draining && !fullRedundancy {
		return errors.New("unsupported storage redundancy profile")
	}
	if len(s.volumes) == 0 {
		return errors.New("complete volume inventory is required")
	}
	nodes, err := indexed(s.nodes)
	if err != nil {
		return err
	}
	storage, err := indexed(s.storageNodes)
	if err != nil {
		return err
	}
	for _, objects := range [][]object{s.volumes, s.replicas, s.engines} {
		if _, err = indexed(objects); err != nil {
			return err
		}
	}
	transitioning := false
	for _, v := range s.volumes {
		engine := text(v, "spec", "dataEngine")
		if engine != "v1" && engine != "v2" || value(v, "spec", "numberOfReplicas") != float64(3) {
			return errors.New("volume engine or required redundancy is outside the migration contract")
		}
		state, health := text(v, "status", "state"), text(v, "status", "robustness")
		transition := draining && (state == "attaching" || state == "detaching")
		attached := state == "attached" && (health == "healthy" || returningHost && health == "degraded")
		suitable := attached || state == "detached" && (health == "healthy" || health == "unknown") || transition && (health == "healthy" || health == "unknown" || health == "degraded")
		if !suitable {
			const refusal = "volume health is not suitable for node maintenance"
			if transitionalAttachmentState(state, health) {
				return unsettledStorageState(refusal)
			}
			return errors.New(refusal)
		}
		currentEngine, modes, err := currentVolumeEngine(s, v, state, transition)
		if err != nil {
			return err
		}
		copies := map[string]bool{}
		for _, r := range s.replicas {
			node := text(r, "spec", "nodeID")
			if node == excludedNode || !healthyCopy(r, v, currentEngine, state, transition, modes, nodes, storage) {
				continue
			}
			copies[node] = true
		}
		if len(copies) < required {
			return unsettledStorageState("the required healthy copies on distinct eligible nodes are not proven for every volume")
		}
		transitioning = transitioning || transition
	}
	if transitioning {
		return errHostStorageTransition
	}
	return nil
}

// currentVolumeEngine returns a volume's single active engine once its data
// engine and state agree with the volume's, with its live replica modes.
func currentVolumeEngine(s inventory, v object, state string, transition bool) (object, map[string]any, error) {
	var currentEngine object
	for _, e := range s.engines {
		if text(e, "spec", "volumeName") == text(v, "metadata", "name") && value(e, "spec", "active") == true {
			if currentEngine != nil {
				return nil, nil, errors.New("volume has multiple active engines")
			}
			currentEngine = e
		}
	}
	const engineRefusal = "the volume's current engine identity and state are not proven"
	if currentEngine == nil || text(currentEngine, "spec", "dataEngine") != text(v, "spec", "dataEngine") {
		return nil, nil, errors.New(engineRefusal)
	}
	currentEngineState := text(currentEngine, "status", "currentState")
	if state == "attached" && currentEngineState != "running" || state == "detached" && currentEngineState != "stopped" ||
		transition && !transitionalInstanceState(currentEngineState) {
		if transitionalInstanceState(currentEngineState) {
			return nil, nil, unsettledStorageState(engineRefusal)
		}
		return nil, nil, errors.New(engineRefusal)
	}
	modes, _ := value(currentEngine, "status", "replicaModeMap").(map[string]any)
	if state == "attached" && modes == nil {
		return nil, nil, unsettledStorageState("attached volume has no live replica-mode evidence")
	}
	return currentEngine, modes, nil
}

// healthyCopy reports whether r is a recorded healthy copy of v, served by its
// current engine from a ready node and disk in the state the volume requires.
func healthyCopy(r, v, currentEngine object, state string, transition bool, modes map[string]any, nodes, storage map[string]object) bool {
	if text(r, "spec", "volumeName") != text(v, "metadata", "name") || text(r, "spec", "failedAt") != "" || value(r, "spec", "active") != true ||
		text(r, "spec", "engineName") != text(currentEngine, "metadata", "name") || text(r, "spec", "dataEngine") != text(v, "spec", "dataEngine") {
		return false
	}
	if _, err := time.Parse(time.RFC3339, text(r, "spec", "healthyAt")); err != nil {
		return false
	}
	node := text(r, "spec", "nodeID")
	nodeStatus, _ := value(nodes[node], "status").(map[string]any)
	if !ready(nodeStatus) || !diskReady(storage[node], r) {
		return false
	}
	current := text(r, "status", "currentState")
	if state == "attached" && (current != "running" || modes[text(r, "metadata", "name")] != "RW") ||
		state == "detached" && current != "stopped" {
		return false
	}
	if transition {
		mode, present := modes[text(r, "metadata", "name")]
		if !transitionalInstanceState(current) || present && mode != "RW" && mode != "WO" {
			return false
		}
	}
	return true
}

func transitionalAttachmentState(state, health string) bool {
	if health != "healthy" && health != "unknown" && health != "degraded" {
		return false
	}
	return state == "attached" || state == "attaching" || state == "detached" || state == "detaching"
}
