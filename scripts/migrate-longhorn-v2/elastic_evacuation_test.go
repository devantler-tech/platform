package main

import (
	"encoding/json"
	"fmt"
	"testing"
)

const elasticTestNode = "autoscale-cx43-a123b456"

func elasticEvacuationFixture() elasticEvacuation {
	s := evacuatedFixture()
	node := s.nodes[0]
	valueObject(node, "metadata")["name"] = elasticTestNode
	valueObject(node, "metadata")["annotations"] = object{
		"cluster-autoscaler.kubernetes.io/scale-down-disabled": "true",
		"storage.platform.devantler.tech/elastic-evacuation":   "evacuation-owner",
	}
	valueObject(node, "metadata")["labels"] = object{"ksail.io/autoscaled": "true", "node.kubernetes.io/instance-type": "cx43"}
	node["spec"] = object{"providerID": "hcloud://123", "unschedulable": true,
		"taints": []any{object{"key": elasticRetirementTaint, "effect": "NoSchedule", "value": text(node, "metadata", "uid")}}}
	valueObject(node, "status")["nodeInfo"] = object{"bootID": "test-boot"}
	servers := []object{{
		"id": float64(123), "name": elasticTestNode, "status": "running",
		"labels": object{"hcloud/node-group": "autoscale-cx43"}, "server_type": object{"name": "cx43"},
		"protection": object{"delete": true, "rebuild": true}, "volumes": []any{},
	}}
	for index, peer := range s.nodes[1:] {
		id := 124 + index
		peer["spec"] = object{"providerID": fmt.Sprintf("hcloud://%d", id)}
		servers = append(servers, object{"id": float64(id), "name": text(peer, "metadata", "name"), "status": "running"})
	}
	storage := resource(elasticTestNode)
	storage["spec"] = object{
		"allowScheduling": false, "evictionRequested": true,
		"disks": object{"raw": object{"allowScheduling": false, "diskType": "block"}},
	}
	storage["status"] = object{"diskStatus": object{"raw": object{
		"diskUUID": "aabbccdd-1111-4444-8444-111111111111", "storageScheduled": float64(0),
		"scheduledReplica": object{}, "scheduledBackingImage": object{},
	}}}
	s.storageNodes = append(s.storageNodes, storage)
	s.orphans, s.pods = []object{}, []object{}
	for _, objects := range [][]object{s.volumes, s.replicas, s.engines} {
		for _, item := range objects {
			valueObject(item, "spec")["dataEngine"] = "v2"
		}
	}
	e := elasticEvacuation{
		Target: elasticEvacuationTarget{
			Node: elasticTestNode, NodeUID: text(node, "metadata", "uid"), BootID: "test-boot", ProviderID: "hcloud://123",
			StorageUID: text(storage, "metadata", "uid"), Ownership: "evacuation-owner",
		},
		Servers: servers, Storage: s, Frontends: []object{}, LonghornAttachments: []object{}, CSIAttachments: []object{},
		DaemonSets: []object{}, InstanceManagers: []object{}, Services: []object{}, EndpointSlices: []object{},
		Shards: []object{}, ShardGroups: []object{},
	}
	setElasticServiceBaseline(e, []elasticServiceRoute{})
	return e
}

func setElasticServiceBaseline(e elasticEvacuation, routes []elasticServiceRoute) {
	baseline, err := json.Marshal(elasticServiceBaseline{
		NodeUID: e.Target.NodeUID, BootID: e.Target.BootID, Owner: e.Target.Ownership, Routes: routes,
	})
	if err != nil {
		panic(err)
	}
	valueObject(e.Storage.nodes[0], "metadata", "annotations")[elasticServiceBaselineAnnotation] = string(baseline)
}

func TestElasticEvacuationRequiresBothFencesAndThreeCopies(t *testing.T) {
	for label, change := range map[string]func(*elasticEvacuation){
		"complete": func(*elasticEvacuation) {},
		"unreported scheduled replica": func(e *elasticEvacuation) {
			disk := valueObject(uniqueOpenBaoObject(e.Storage.storageNodes, e.Target.Node), "status", "diskStatus", "raw")
			disk["scheduledReplica"] = object{"pending-replica": float64(1)}
		},
		"inactive replica references retiring disk": func(e *elasticEvacuation) {
			disk := uniqueOpenBaoObject(e.Storage.storageNodes, e.Target.Node)
			replica := resource("inactive-on-retiring-disk")
			replica["spec"] = object{
				"dataEngine": "v2", "active": false,
				"volumeName": text(e.Storage.volumes[0], "metadata", "name"),
				"diskID":     text(disk, "status", "diskStatus", "raw", "diskUUID"),
			}
			e.Storage.replicas = append(e.Storage.replicas, replica)
		},
		"duplicate retiring disk identity": func(e *elasticEvacuation) {
			storage := uniqueOpenBaoObject(e.Storage.storageNodes, e.Target.Node)
			disks := valueObject(storage, "spec", "disks")
			statuses := valueObject(storage, "status", "diskStatus")
			disks["duplicate"], statuses["duplicate"] = disks["raw"], statuses["raw"]
		},
		"unreported scheduled backing image": func(e *elasticEvacuation) {
			disk := valueObject(uniqueOpenBaoObject(e.Storage.storageNodes, e.Target.Node), "status", "diskStatus", "raw")
			disk["scheduledBackingImage"] = object{"pending-backing-image": float64(1)}
		},
		"missing backing image status": func(e *elasticEvacuation) {
			disk := valueObject(uniqueOpenBaoObject(e.Storage.storageNodes, e.Target.Node), "status", "diskStatus", "raw")
			delete(disk, "scheduledBackingImage")
		},
		"scheduled storage remains": func(e *elasticEvacuation) {
			disk := valueObject(uniqueOpenBaoObject(e.Storage.storageNodes, e.Target.Node), "status", "diskStatus", "raw")
			disk["storageScheduled"] = float64(1)
		},
		"unmatched disk status": func(e *elasticEvacuation) {
			statuses := valueObject(uniqueOpenBaoObject(e.Storage.storageNodes, e.Target.Node), "status", "diskStatus")
			statuses["old-disk"] = statuses["raw"]
			delete(statuses, "raw")
		},
		"provider deletion opens": func(e *elasticEvacuation) {
			valueObject(e.Servers[0], "protection")["delete"] = false
		},
		"provider server replaced": func(e *elasticEvacuation) { e.Servers[0]["id"] = float64(456) },
		"fixed migration pool": func(e *elasticEvacuation) {
			valueObject(e.Servers[0], "labels")["hcloud/node-group"] = "autoscale-longhorn-v2"
		},
		"provider disk attached": func(e *elasticEvacuation) { e.Servers[0]["volumes"] = []any{float64(5)} },
		"Kubernetes annotation lost": func(e *elasticEvacuation) {
			delete(valueObject(e.Storage.nodes[0], "metadata", "annotations"), "cluster-autoscaler.kubernetes.io/scale-down-disabled")
		},
		"another operation owns the cordon": func(e *elasticEvacuation) {
			valueObject(e.Storage.nodes[0], "metadata", "annotations")["storage.platform.devantler.tech/elastic-evacuation"] = "other"
		},
		"new boot": func(e *elasticEvacuation) {
			valueObject(e.Storage.nodes[0], "status", "nodeInfo")["bootID"] = "new-boot"
		},
		"target is unready": func(e *elasticEvacuation) {
			valueObject(e.Storage.nodes[0], "status")["conditions"] = []any{}
		},
		"retirement taint has stale UID": func(e *elasticEvacuation) {
			valueObject(e.Storage.nodes[0], "spec")["taints"] = []any{
				object{"key": elasticRetirementTaint, "effect": "NoSchedule", "value": "previous-node-uid"},
			}
		},
		"registered disk is not raw block storage": func(e *elasticEvacuation) {
			valueObject(e.Storage.storageNodes[3], "spec", "disks", "raw")["diskType"] = "filesystem"
		},
		"shard remains on the worker": func(e *elasticEvacuation) {
			shard := resource("active-shard")
			shard["spec"] = object{"nodeID": elasticTestNode}
			e.Shards = []object{shard}
		},
		"shard group inventory missing": func(e *elasticEvacuation) { e.ShardGroups = nil },
		"another worker is cordoned": func(e *elasticEvacuation) {
			valueObject(e.Storage.nodes[1], "spec")["unschedulable"] = true
		},
		"a peer replica can be evicted": func(e *elasticEvacuation) {
			valueObject(e.Storage.storageNodes[0], "spec")["evictionRequested"] = true
		},
		"storage reopened": func(e *elasticEvacuation) {
			valueObject(e.Storage.storageNodes[3], "spec")["allowScheduling"] = true
		},
		"an individual disk accepts replicas": func(e *elasticEvacuation) {
			valueObject(e.Storage.storageNodes[3], "spec", "disks", "raw")["allowScheduling"] = true
		},
		"runtime still has a frontend": func(e *elasticEvacuation) {
			frontend := resource("active-frontend")
			frontend["spec"] = object{"nodeID": elasticTestNode}
			e.Frontends = []object{frontend}
		},
		"stopped engine still has a target assignment": func(e *elasticEvacuation) {
			engine := resource("stopped-target-engine")
			engine["spec"] = object{"dataEngine": "v2", "nodeID": elasticTestNode, "desireState": "running"}
			engine["status"] = object{"currentState": "stopped"}
			e.Storage.engines = append(e.Storage.engines, engine)
		},
		"frontend list missing":         func(e *elasticEvacuation) { e.Frontends = nil },
		"instance manager list missing": func(e *elasticEvacuation) { e.InstanceManagers = nil },
		"CSI user still holds a ticket": func(e *elasticEvacuation) {
			ticket := resource("csi-ticket")
			ticket["spec"] = object{"nodeName": elasticTestNode}
			e.CSIAttachments = []object{ticket}
		},
		"Longhorn still holds a ticket": func(e *elasticEvacuation) {
			ticket := resource("longhorn-ticket")
			ticket["spec"] = object{"attachmentTickets": object{"ticket": object{"nodeID": elasticTestNode}}}
			e.LonghornAttachments = []object{ticket}
		},
		"remaining copy moved to target": func(e *elasticEvacuation) {
			valueObject(e.Storage.replicas[0], "spec")["nodeID"] = elasticTestNode
		},
		"one copy still rebuilding": func(e *elasticEvacuation) {
			valueObject(e.Storage.engines[0], "status", "replicaModeMap")["active-replica-1"] = "WO"
		},
		"two remaining nodes refer to the same server": func(e *elasticEvacuation) {
			valueObject(e.Storage.nodes[2], "spec")["providerID"] = text(e.Storage.nodes[1], "spec", "providerID")
		},
		"one remaining server is missing": func(e *elasticEvacuation) { e.Servers = e.Servers[:3] },
		"one remaining server has a different name": func(e *elasticEvacuation) {
			e.Servers[1]["name"] = "same-id-different-server"
		},
		"one remaining server is stopped": func(e *elasticEvacuation) { e.Servers[1]["status"] = "off" },
		"provider reports an ambiguous identity": func(e *elasticEvacuation) {
			e.Servers = append(e.Servers, e.Servers[1])
		},
		"retained copy missing": func(e *elasticEvacuation) { e.Storage.replicas = e.Storage.replicas[:5] },
		"legacy volume and its copies remain": func(e *elasticEvacuation) {
			volume := text(e.Storage.volumes[0], "metadata", "name")
			valueObject(e.Storage.volumes[0], "spec")["dataEngine"] = "v1"
			for _, objects := range [][]object{e.Storage.replicas, e.Storage.engines} {
				for _, item := range objects {
					if text(item, "spec", "volumeName") == volume {
						valueObject(item, "spec")["dataEngine"] = "v1"
					}
				}
			}
		},
		"database still on node": func(e *elasticEvacuation) {
			pod := resource("db")
			pod["spec"] = object{"nodeName": elasticTestNode}
			pod["status"] = object{"phase": "Running"}
			e.Storage.pods = []object{pod}
		},
	} {
		t.Run(label, func(t *testing.T) {
			e := elasticEvacuationFixture()
			change(&e)
			if err := verifyElasticEvacuation(e); (err == nil) != (label == "complete") {
				t.Fatalf("unexpected proof verdict: %v", err)
			}
		})
	}
}

func TestElasticEvacuationAllowsOnlyAProvenIdleInstanceManager(t *testing.T) {
	for _, fault := range []string{"", "empty target", "current engine", "unregistered replica", "unknown backing image", "wrong owner", "new process epoch", "unobserved running manager"} {
		t.Run(fault, func(t *testing.T) {
			e := elasticEvacuationFixture()
			manager, pod := resource("instance-manager-example"), resource("instance-manager-example")
			valueObject(manager, "metadata")["uid"] = "uid-current-manager"
			valueObject(manager, "metadata")["namespace"] = "longhorn-system"
			valueObject(pod, "metadata")["namespace"] = "longhorn-system"
			owner := object{"apiVersion": "longhorn.io/v1beta2", "kind": "InstanceManager", "controller": true, "name": "instance-manager-example", "uid": "uid-current-manager"}
			valueObject(pod, "metadata")["ownerReferences"] = []any{owner}
			pod["spec"] = object{"nodeName": elasticTestNode}
			pod["status"] = object{"phase": "Running", "podIP": "192.0.2.2", "conditions": readyConditions()}
			manager["spec"] = object{"nodeID": elasticTestNode, "type": "aio", "dataEngine": "v2"}
			manager["status"] = object{"currentState": "running", "ip": "192.0.2.2", "apiVersion": float64(7), "backingImages": object{}}
			e.InstanceManagers, e.Storage.pods = []object{manager}, []object{pod}
			switch fault {
			case "empty target":
				e.InstanceManagers, e.Storage.pods = []object{}, []object{}
			case "current engine":
				valueObject(manager, "status")["instanceEngines"] = object{"engine": object{}}
			case "unregistered replica":
				valueObject(manager, "status")["instanceReplicas"] = object{"replica": object{}}
			case "unknown backing image":
				valueObject(manager, "status")["backingImages"] = true
			case "wrong owner":
				owner["uid"] = "uid-old-manager"
			case "new process epoch":
				valueObject(pod, "status")["podIP"] = "192.0.2.3"
			case "unobserved running manager":
				e.Storage.pods = []object{}
			}
			if err := verifyElasticEvacuation(e); (err == nil) != (fault == "" || fault == "empty target") {
				t.Fatalf("unexpected runtime decision: %v", err)
			}
		})
	}
}

func TestElasticEvacuationOnlyAllowsOwnedDaemonPodsWithoutClaims(t *testing.T) {
	for _, fault := range []string{"", "claim", "wrong UID", "missing controller"} {
		t.Run(fault, func(t *testing.T) {
			e := elasticEvacuationFixture()
			pod, owner := resource("node-monitor-xa1"), resource("node-monitor")
			valueObject(owner, "metadata")["namespace"] = "observability"
			valueObject(pod, "metadata")["namespace"] = "observability"
			controller := object{"apiVersion": "apps/v1", "kind": "DaemonSet", "controller": true, "name": "node-monitor", "uid": text(owner, "metadata", "uid")}
			valueObject(pod, "metadata")["ownerReferences"] = []any{controller}
			pod["spec"] = object{"nodeName": elasticTestNode, "volumes": []any{object{"name": "log", "emptyDir": object{}}}}
			pod["status"] = object{"phase": "Running"}
			e.Storage.pods, e.DaemonSets = []object{pod}, []object{owner}
			switch fault {
			case "claim":
				valueObject(pod, "spec")["volumes"] = []any{object{"name": "log", "persistentVolumeClaim": object{"claimName": "store"}}}
			case "wrong UID":
				controller["uid"] = "previous"
			case "missing controller":
				e.DaemonSets = []object{}
			}
			if err := verifyElasticEvacuation(e); (err == nil) != (fault == "") {
				t.Fatalf("unexpected daemon decision: %v", err)
			}
		})
	}
}

func TestElasticEvacuationKeepsAReadyEndpointForServicesOnTheTarget(t *testing.T) {
	for _, fault := range []string{
		"", "internal node-local service", "internal local service with an external IP", "only target",
		"different service UID", "foreign manager", "different address family", "different port", "stale peer IP",
		"nonserving endpoint", "unready pod", "peer cordoned", "external local policy", "missing endpoint inventory",
		"missing baseline", "foreign baseline", "only replacement", "replacement pending", "all endpoints removed",
		"service replaced", "unrelated idle service", "unrelated null endpoints", "recorded route with null endpoints",
		"missing endpoints field", "malformed endpoints field", "unrecorded route with a ready peer",
	} {
		t.Run(fault, func(t *testing.T) {
			e := elasticEvacuationFixture()
			const namespace = "observability"
			daemon, original, peer := resource("agent"), resource("agent-original"), resource("agent-peer")
			for _, item := range []object{daemon, original, peer} {
				valueObject(item, "metadata")["namespace"] = namespace
			}
			for _, pod := range []object{original, peer} {
				valueObject(pod, "metadata")["ownerReferences"] = []any{object{"apiVersion": "apps/v1", "kind": "DaemonSet", "controller": true, "name": "agent", "uid": text(daemon, "metadata", "uid")}}
				pod["status"] = object{"phase": "Running", "conditions": readyConditions()}
			}
			original["spec"], peer["spec"] = object{"nodeName": elasticTestNode}, object{"nodeName": "storage-1"}
			valueObject(original, "status")["podIP"], valueObject(peer, "status")["podIP"] = "192.0.2.1", "192.0.2.2"
			svc := resource("agent")
			valueObject(svc, "metadata")["namespace"] = namespace
			svc["spec"] = object{"type": "ClusterIP"}
			makeEndpoint := func(pod object) object {
				return object{"nodeName": text(pod, "spec", "nodeName"), "conditions": object{"ready": true, "serving": true},
					"addresses": []any{text(pod, "status", "podIP")},
					"targetRef": object{"kind": "Pod", "namespace": namespace, "name": text(pod, "metadata", "name"), "uid": text(pod, "metadata", "uid")}}
			}
			makeSlice := func(name string, endpoints ...any) object {
				slice := resource(name)
				metadata := valueObject(slice, "metadata")
				metadata["namespace"] = namespace
				metadata["labels"] = object{"kubernetes.io/service-name": "agent", "endpointslice.kubernetes.io/managed-by": "endpointslice-controller.k8s.io"}
				metadata["ownerReferences"] = []any{object{"apiVersion": "v1", "kind": "Service", "name": "agent", "uid": text(svc, "metadata", "uid"), "controller": true}}
				slice["addressType"] = "IPv4"
				slice["ports"] = []any{object{"name": "metrics", "protocol": "TCP", "port": float64(9000)}}
				slice["endpoints"] = endpoints
				return slice
			}
			offTarget := makeEndpoint(peer)
			first, second := makeSlice("agent-original", makeEndpoint(original)), makeSlice("agent-peer", offTarget)
			e.DaemonSets, e.Storage.pods, e.Services, e.EndpointSlices = []object{daemon}, []object{original, peer}, []object{svc}, []object{first, second}
			if fault == "unrelated null endpoints" {
				idle := resource("idle-canary")
				valueObject(idle, "metadata")["namespace"] = namespace
				idle["spec"] = object{"type": "ClusterIP"}
				idleSlice := makeSlice("idle-canary")
				valueObject(idleSlice, "metadata", "labels")["kubernetes.io/service-name"] = "idle-canary"
				owner := elasticController(idleSlice)
				owner["name"], owner["uid"] = "idle-canary", text(idle, "metadata", "uid")
				idleSlice["endpoints"] = nil
				e.Services = append(e.Services, idle)
				e.EndpointSlices = append(e.EndpointSlices, idleSlice)
			}
			if fault != "unrecorded route with a ready peer" && fault != "internal node-local service" && fault != "internal local service with an external IP" {
				nodes, err := indexed(e.Storage.nodes)
				if err != nil {
					t.Fatal(err)
				}
				baseline, err := captureElasticServiceBaseline(e, nodes)
				if err != nil {
					t.Fatal(err)
				}
				valueObject(e.Storage.nodes[0], "metadata", "annotations")[elasticServiceBaselineAnnotation] = baseline
			}
			switch fault {
			case "internal node-local service", "internal local service with an external IP":
				svc["spec"] = object{"type": "ClusterIP", "clusterIP": "192.0.2.10", "internalTrafficPolicy": "Local"}
				if fault == "internal local service with an external IP" {
					valueObject(svc, "spec")["externalIPs"] = []any{"192.0.2.11"}
				}
				e.EndpointSlices = []object{first}
			case "only target":
				e.EndpointSlices = []object{first}
			case "different service UID":
				owner := elasticController(second)
				owner["uid"] = "foreign-service"
			case "foreign manager":
				valueObject(second, "metadata", "labels")["endpointslice.kubernetes.io/managed-by"] = "other.example.com"
			case "different address family":
				second["addressType"] = "IPv6"
			case "different port":
				second["ports"] = []any{object{"name": "health", "protocol": "TCP", "port": float64(9001)}}
			case "stale peer IP":
				offTarget["addresses"] = []any{"192.0.2.3"}
			case "nonserving endpoint":
				valueObject(offTarget, "conditions")["serving"] = false
			case "unready pod":
				valueObject(peer, "status")["conditions"] = []any{}
			case "peer cordoned":
				valueObject(e.Storage.nodes[1], "spec")["unschedulable"] = true
			case "external local policy":
				svc["spec"] = object{"type": "LoadBalancer", "externalTrafficPolicy": "Local"}
			case "missing endpoint inventory":
				e.EndpointSlices = nil
			case "recorded route with null endpoints":
				e.Storage.pods, e.EndpointSlices = []object{peer}, []object{second}
				second["endpoints"] = nil
			case "missing endpoints field":
				delete(second, "endpoints")
			case "malformed endpoints field":
				second["endpoints"] = object{"ready": true}
			case "missing baseline":
				delete(valueObject(e.Storage.nodes[0], "metadata", "annotations"), elasticServiceBaselineAnnotation)
			case "foreign baseline":
				foreign := e
				foreign.Target.Ownership = "other-evacuation"
				setElasticServiceBaseline(foreign, []elasticServiceRoute{})
			case "only replacement", "replacement pending", "all endpoints removed", "service replaced", "unrelated idle service":
				e.Storage.pods, e.EndpointSlices = []object{peer}, []object{second}
				switch fault {
				case "replacement pending":
					valueObject(peer, "status")["conditions"] = []any{}
					valueObject(offTarget, "conditions")["ready"] = false
				case "all endpoints removed":
					e.EndpointSlices = []object{}
				case "service replaced":
					valueObject(svc, "metadata")["uid"] = "new-service"
					elasticController(second)["uid"] = "new-service"
				case "unrelated idle service":
					idle := resource("idle-canary")
					valueObject(idle, "metadata")["namespace"] = namespace
					idle["spec"] = object{"type": "ClusterIP", "selector": object{"app": "idle"}}
					e.Services = append(e.Services, idle)
				}
			}
			accepted := fault == "" || fault == "internal node-local service" || fault == "only replacement" ||
				fault == "unrelated idle service" || fault == "unrelated null endpoints"
			if err := verifyElasticEvacuation(e); (err == nil) != accepted {
				t.Fatalf("unexpected service continuity decision: %v", err)
			}
		})
	}
}
