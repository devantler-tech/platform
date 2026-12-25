package main

import (
	"errors"
	"regexp"
	"strconv"

	"github.com/devantler-tech/platform/internal/longhornmigration"
)

const (
	elasticEvacuationOwner = "storage.platform.devantler.tech/elastic-evacuation"
	elasticRetirementTaint = "storage.platform.devantler.tech/elastic-retirement"
)

var elasticNodeName = regexp.MustCompile(`^(autoscale-(cx43|cx53))-[0-9a-f]{1,16}$`)

type elasticEvacuationTarget struct {
	Node, NodeUID, BootID, ProviderID, StorageUID, Ownership string
}

type elasticEvacuation struct {
	Target                                                     elasticEvacuationTarget
	Servers                                                    []object
	Storage                                                    inventory
	Frontends, LonghornAttachments, CSIAttachments, DaemonSets []object
	Shards, ShardGroups                                        []object
	InstanceManagers                                           []object
	Services, EndpointSlices                                   []object
}

// Verify a still-fenced worker. The provider inventory binds the target and
// surviving nodes to distinct running servers.
// The caller must keep both scheduling fences while releasing ownership.
func verifyElasticEvacuation(observed elasticEvacuation) error {
	target := observed.Target
	group := elasticNodeName.FindStringSubmatch(target.Node)
	if len(group) != 3 || target.NodeUID == "" || target.BootID == "" || target.StorageUID == "" ||
		target.Ownership == "" || !providerStatsHost.MatchString(target.ProviderID) {
		return errors.New("the elastic evacuation target identity is incomplete")
	}
	s := observed.Storage
	if s.replicas == nil || s.orphans == nil || s.pods == nil || observed.Frontends == nil || observed.Shards == nil ||
		observed.ShardGroups == nil || observed.CSIAttachments == nil ||
		observed.LonghornAttachments == nil || observed.DaemonSets == nil || observed.InstanceManagers == nil {
		return errors.New("the elastic removal inventory is incomplete")
	}
	nodes, nodeErr := indexed(s.nodes)
	storage, storageErr := indexed(s.storageNodes)
	node, longhorn := nodes[target.Node], storage[target.Node]
	if nodeErr != nil || storageErr != nil || !elasticWorkerFenced(node, longhorn, target, group[2]) {
		return errors.New("the same Ready elastic worker must retain both scheduling fences")
	}
	if !elasticNodeDisksEmpty(longhorn, s.replicas) {
		return errors.New("every retiring disk must report an empty schedule and have no replica references")
	}
	for name, peer := range nodes {
		if name == target.Node {
			continue
		}
		peerStorage := storage[name]
		if value(peer, "spec", "unschedulable") == true ||
			text(peer, "metadata", "annotations", elasticEvacuationOwner) != "" ||
			text(peer, "metadata", "annotations", fenceAnnotation) != "" ||
			value(peerStorage, "spec", "evictionRequested") == true {
			return errors.New("another worker is already in maintenance or evacuation")
		}
		for _, disk := range valueObject(peerStorage, "spec", "disks") {
			spec, ok := disk.(object)
			if !ok || value(spec, "evictionRequested") == true {
				return errors.New("a peer disk is being evacuated or its state is unknown")
			}
		}
	}
	for _, objects := range [][]object{s.volumes, s.engines, s.replicas} {
		for _, item := range objects {
			if text(item, "spec", "dataEngine") != "v2" {
				return errors.New("the storage inventory has not reached V2-only operation")
			}
		}
	}
	servers, err := bindElasticProviderNodes(nodes, observed.Servers)
	if err != nil {
		return err
	}
	if !elasticProviderFenced(servers[target.Node], group[1], group[2]) {
		return errors.New("the owned elastic server and its provider protection are not proven")
	}
	if err := verifyEvacuated(target.Node, s); err != nil {
		return err
	}
	if err := verifyElasticConsumers(observed); err != nil {
		return err
	}
	return verifyElasticServiceEndpoints(observed, nodes)
}

func bindElasticProviderNodes(nodes map[string]object, servers []object) (map[string]object, error) {
	unverified := errors.New("node inventory does not resolve to distinct running Hetzner servers")
	byID := make(map[string]object, len(servers))
	for _, server := range servers {
		id, ok := server["id"].(float64)
		if !ok || id < 1 || id > (1<<53)-1 || id != float64(int64(id)) {
			return nil, unverified
		}
		providerID := "hcloud://" + strconv.FormatInt(int64(id), 10)
		if byID[providerID] != nil {
			return nil, unverified
		}
		byID[providerID] = server
	}
	bound := make(map[string]object, len(nodes))
	for name, node := range nodes {
		server := byID[text(node, "spec", "providerID")]
		if text(server, "name") != name || text(server, "status") != "running" {
			return nil, unverified
		}
		bound[name] = server
	}
	return bound, nil
}

func elasticProviderFenced(server object, group, serverType string) bool {
	attached, present := server["volumes"].([]any)
	return text(server, "labels", "hcloud/node-group") == group && text(server, "server_type", "name") == serverType &&
		value(server, "protection", "delete") == true && value(server, "protection", "rebuild") == true &&
		present && len(attached) == 0
}

func elasticWorkerFenced(node, longhorn object, target elasticEvacuationTarget, serverType string) bool {
	if text(node, "metadata", "uid") != target.NodeUID || !ready(valueObject(node, "status")) ||
		value(node, "metadata", "deletionTimestamp") != nil || value(longhorn, "metadata", "deletionTimestamp") != nil ||
		text(node, "status", "nodeInfo", "bootID") != target.BootID || text(node, "spec", "providerID") != target.ProviderID ||
		text(node, "metadata", "labels", "ksail.io/autoscaled") != "true" ||
		text(node, "metadata", "labels", "node.kubernetes.io/instance-type") != serverType ||
		text(node, "metadata", "annotations", longhornmigration.ScaleDownDisabled) != "true" ||
		text(node, "metadata", "annotations", elasticEvacuationOwner) != target.Ownership ||
		!hasElasticRetirementTaint(node, target.NodeUID) ||
		value(node, "spec", "unschedulable") != true || text(longhorn, "metadata", "uid") != target.StorageUID ||
		value(longhorn, "spec", "allowScheduling") != false || value(longhorn, "spec", "evictionRequested") != true {
		return false
	}
	disks, ok := value(longhorn, "spec", "disks").(object)
	if !ok || len(disks) == 0 {
		return false
	}
	rawDisk := false
	for _, raw := range disks {
		disk, ok := raw.(object)
		if !ok || value(disk, "allowScheduling") != false {
			return false
		}
		rawDisk = rawDisk || text(disk, "diskType") == "block"
	}
	return rawDisk
}

func elasticNodeDisksEmpty(node object, replicas []object) bool {
	disks := valueObject(node, "spec", "disks")
	statuses := valueObject(node, "status", "diskStatus")
	if len(disks) == 0 || len(disks) != len(statuses) {
		return false
	}
	retiringDisks := make(map[string]bool, len(disks))
	for name := range disks {
		status := valueObject(statuses, name)
		id := text(status, "diskUUID")
		if !isolationUID.MatchString(id) || retiringDisks[id] || !elasticDiskScheduleEmpty(status) {
			return false
		}
		retiringDisks[id] = true
	}
	for _, replica := range replicas {
		if retiringDisks[text(replica, "spec", "diskID")] {
			return false
		}
	}
	return true
}

func elasticDiskScheduleEmpty(status object) bool {
	replicas, hasReplicas := status["scheduledReplica"].(object)
	backingImages, hasBackingImages := status["scheduledBackingImage"].(object)
	return hasReplicas && hasBackingImages && len(replicas) == 0 && len(backingImages) == 0 &&
		status["storageScheduled"] == float64(0)
}

func hasElasticRetirementTaint(node object, uid string) bool {
	taints, _ := value(node, "spec", "taints").([]any)
	matching := 0
	for _, raw := range taints {
		taint, _ := raw.(object)
		if text(taint, "key") != elasticRetirementTaint {
			continue
		}
		if text(taint, "value") != uid || text(taint, "effect") != "NoSchedule" {
			return false
		}
		matching++
	}
	return matching == 1
}

func verifyElasticConsumers(e elasticEvacuation) error {
	target := e.Target.Node
	occupied := errors.New("the elastic worker still has a workload or storage attachment")
	for _, objects := range [][]object{e.LonghornAttachments, e.CSIAttachments} {
		if _, err := indexed(objects); err != nil {
			return err
		}
	}
	for _, objects := range [][]object{e.Storage.engines, e.Frontends, e.Shards, e.ShardGroups} {
		if _, err := indexed(objects); err != nil {
			return err
		}
		for _, instance := range objects {
			if text(instance, "spec", "nodeID") == target || text(instance, "status", "currentNodeID") == target {
				return occupied
			}
		}
	}
	for _, v := range e.Storage.volumes {
		if text(v, "spec", "nodeID") == target || text(v, "status", "currentNodeID") == target ||
			text(v, "status", "currentEngineNodeID") == target {
			return occupied
		}
	}
	for _, attachment := range e.CSIAttachments {
		node := text(attachment, "spec", "nodeName")
		if node == "" || node == target {
			return occupied
		}
	}
	for _, attachment := range e.LonghornAttachments {
		raw := value(attachment, "spec", "attachmentTickets")
		tickets, ok := raw.(object)
		if raw != nil && !ok {
			return occupied
		}
		for _, raw := range tickets {
			ticket, ok := raw.(object)
			if node := text(ticket, "nodeID"); !ok || node == "" || node == target {
				return occupied
			}
		}
	}
	idleManagers, err := elasticIdleManagerPods(e)
	if err != nil {
		return err
	}
	for _, pod := range e.Storage.pods {
		phase := text(pod, "status", "phase")
		if text(pod, "spec", "nodeName") == target && phase != "Succeeded" && phase != "Failed" &&
			!idleManagers[text(pod, "metadata", "uid")] && !elasticDaemonPod(pod, e.DaemonSets) {
			return occupied
		}
	}
	return nil
}

func elasticIdleManagerPods(e elasticEvacuation) (map[string]bool, error) {
	managers, err := indexed(e.InstanceManagers)
	if err != nil {
		return nil, err
	}
	result := map[string]bool{}
	unverified := errors.New("the elastic worker's idle Longhorn processes are not proven")
	for name, manager := range managers {
		if text(manager, "spec", "nodeID") != e.Target.Node {
			continue
		}
		engine := text(manager, "spec", "dataEngine")
		if text(manager, "metadata", "namespace") != "longhorn-system" || text(manager, "spec", "type") != "aio" ||
			(engine != "v1" && engine != "v2") {
			return nil, unverified
		}
		for _, field := range []string{"instanceEngines", "instanceEngineFrontends", "instanceReplicas",
			"instanceShards", "instanceShardGroups", "backingImages"} {
			raw := value(manager, "status", field)
			processes, ok := raw.(object)
			if raw != nil && (!ok || len(processes) != 0) {
				return nil, unverified
			}
		}
		var pod object
		for _, candidate := range e.Storage.pods {
			if text(candidate, "metadata", "namespace") == "longhorn-system" && text(candidate, "metadata", "name") == name {
				if pod != nil {
					return nil, unverified
				}
				pod = candidate
			}
		}
		if text(manager, "status", "currentState") == "stopped" && pod == nil {
			continue
		}
		id := text(pod, "metadata", "uid")
		owner := elasticController(pod)
		ip := text(pod, "status", "podIP")
		api, knownAPI := value(manager, "status", "apiVersion").(float64)
		if text(manager, "status", "currentState") != "running" || !knownAPI || api < 1 || ip == "" ||
			ip != text(manager, "status", "ip") || text(pod, "spec", "nodeName") != e.Target.Node || id == "" ||
			text(pod, "status", "phase") != "Running" || !ready(valueObject(pod, "status")) ||
			value(pod, "metadata", "deletionTimestamp") != nil || text(owner, "apiVersion") != "longhorn.io/v1beta2" ||
			text(owner, "kind") != "InstanceManager" || text(owner, "name") != name ||
			text(owner, "uid") != text(manager, "metadata", "uid") {
			return nil, unverified
		}
		result[id] = true
	}
	return result, nil
}

func elasticDaemonPod(pod object, daemons []object) bool {
	if value(pod, "metadata", "deletionTimestamp") != nil {
		return false
	}
	volumes, _ := value(pod, "spec", "volumes").([]any)
	for _, raw := range volumes {
		volume, ok := raw.(object)
		if !ok || value(volume, "persistentVolumeClaim") != nil || value(volume, "ephemeral") != nil ||
			value(volume, "csi") != nil {
			return false
		}
	}
	controller := elasticController(pod)
	name, uid := text(controller, "name"), text(controller, "uid")
	namespace := text(pod, "metadata", "namespace")
	if name == "" || uid == "" || namespace == "" ||
		text(controller, "apiVersion") != "apps/v1" || text(controller, "kind") != "DaemonSet" {
		return false
	}
	matches := 0
	for _, daemon := range daemons {
		if text(daemon, "metadata", "namespace") == namespace && text(daemon, "metadata", "name") == name {
			if text(daemon, "metadata", "uid") != uid || value(daemon, "metadata", "deletionTimestamp") != nil {
				return false
			}
			matches++
		}
	}
	return matches == 1
}

func elasticController(pod object) object {
	owners, _ := value(pod, "metadata", "ownerReferences").([]any)
	var controller object
	for _, raw := range owners {
		owner, ok := raw.(object)
		if !ok {
			return nil
		}
		if value(owner, "controller") == true {
			if controller != nil {
				return nil
			}
			controller = owner
		}
	}
	return controller
}
