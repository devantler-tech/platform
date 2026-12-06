package main

import "testing"

func TestElasticEnrollmentRequiresProtectedEmptyLocalStorage(t *testing.T) {
	for _, lack := range []string{"", "provider", "scale down", "disk shape", "raw UUID", "existing replicas",
		"scheduled backing image", "missing replica schedule", "active evacuation", "old retirement taint", "different node"} {
		t.Run(lack, func(t *testing.T) {
			e := elasticEvacuationFixture()
			node, storage := e.Storage.nodes[0], e.Storage.storageNodes[3]
			valueObject(node, "metadata", "annotations")[elasticEnrollmentOwner] = e.Target.Ownership
			delete(valueObject(node, "metadata", "annotations"), elasticEvacuationOwner)
			valueObject(node, "spec")["unschedulable"] = false
			delete(valueObject(node, "spec"), "taints")
			valueObject(node, "status", "nodeInfo")["architecture"] = "amd64"
			nodeStatus := valueObject(node, "status")
			nodeStatus["allocatable"] = object{"hugepages-2Mi": "2Gi"}
			nodeStatus["capacity"] = object{"hugepages-2Mi": "2Gi"}
			conditions := nodeStatus["conditions"].([]any)
			for _, pressure := range []string{"MemoryPressure", "DiskPressure", "PIDPressure"} {
				conditions = append(conditions, object{"type": pressure, "status": "False"})
			}
			nodeStatus["conditions"] = conditions
			valueObject(storage, "spec")["disks"] = blockDisks()
			status := object{"diskUUID": "aabbccdd-1111-4444-8444-111111111111", "storageScheduled": float64(0),
				"scheduledReplica": object{}, "scheduledBackingImage": object{}}
			storage["status"] = object{"diskStatus": object{"longhorn-v2": status}}
			partition := func(name, path, mapper, uuid string, bytes float64) object {
				return object{
					"metadata": object{"id": name},
					"spec": object{"phase": "ready", "type": "partition", "encryptionProvider": "luks2", "encryptionLockedToState": true,
						"location": path, "mountLocation": mapper, "parentLocation": "/dev/sda", "partitionUUID": uuid,
						"configuredEncryptionKeys": []any{"nodeID"}, "size": bytes},
				}
			}
			raw := partition("r-longhorn", "/dev/sda7", "/dev/dm-3", "a0000000-0000-0000-0000-000000000001", float64(permanentRawDiskGiB<<30))
			ephemeral := partition("EPHEMERAL", "/dev/sda6", "/dev/dm-2", "a0000000-0000-0000-0000-000000000002", float64(41<<30))
			valueObject(ephemeral, "spec")["uuid"] = "a0000000-0000-0000-0000-000000000003"
			switch lack {
			case "provider":
				valueObject(e.Servers[0], "protection")["delete"] = false
			case "scale down":
				delete(valueObject(node, "metadata", "annotations"), "cluster-autoscaler.kubernetes.io/scale-down-disabled")
			case "disk shape":
				valueObject(storage, "spec", "disks", "longhorn-v2")["path"] = "/dev/sdb"
			case "raw UUID":
				valueObject(raw, "spec")["partitionUUID"] = text(ephemeral, "spec", "partitionUUID")
			case "existing replicas":
				valueObject(e.Storage.replicas[0], "spec")["nodeID"] = elasticTestNode
			case "scheduled backing image":
				status["scheduledBackingImage"] = object{"pending-backing-image": float64(1)}
			case "missing replica schedule":
				delete(status, "scheduledReplica")
			case "active evacuation":
				valueObject(node, "metadata", "annotations")[elasticEvacuationOwner] = "evacuation-owner"
			case "old retirement taint":
				valueObject(node, "spec")["taints"] = []any{object{"key": elasticRetirementTaint, "effect": "NoSchedule", "value": "previous-worker"}}
			case "different node":
				valueObject(node, "metadata")["uid"] = "replacement-node"
			}
			_, err := verifyElasticEnrollment(e.Target, e.Storage, e.Servers, raw, ephemeral)
			if (err == nil) != (lack == "") {
				t.Fatalf("enrollment readiness on %q: %v", lack, err)
			}
		})
	}
}

func TestElasticEnrollmentAllowsOnlyTheFixedNativeReads(t *testing.T) {
	for _, command := range []struct {
		program string
		args    []string
		permit  bool
	}{
		{"kubectl", []string{"--context=admin@prod", "--request-timeout=20s", "get", "nodes", "--output=json"}, true},
		{"kubectl", []string{"--context=admin@prod", "--request-timeout=20s", "get", "settings.longhorn.io", "v1-data-engine", "--output=json", "--namespace=longhorn-system"}, true},
		{"kubectl", []string{"--context=admin@prod", "--request-timeout=20s", "get", "settings.longhorn.io", "backup-target", "--output=json", "--namespace=longhorn-system"}, false},
		{"kubectl", []string{"--context=admin@prod", "--request-timeout=20s", "delete", "nodes", "--output=json"}, false},
		{"kubectl", []string{"--context=admin@prod", "--request-timeout=20s", "get", "services", "--output=json", "--all-namespaces"}, false},
		{"talosctl", []string{"--nodes=10.0.4.4", "get", "volumestatus", "r-longhorn", "--output=json"}, true},
		{"talosctl", []string{"--nodes=10.0.4.4", "get", "volumestatus", "EPHEMERAL", "--output=json"}, true},
		{"talosctl", []string{"--nodes=10.0.4.4", "get", "volumestatus", "STATE", "--output=json"}, false},
		{"talosctl", []string{"--nodes=192.0.2.4", "get", "volumestatus", "r-longhorn", "--output=json"}, false},
		{"talosctl", []string{"--nodes=10.0.4.4", "reset", "volumestatus", "r-longhorn", "--output=json"}, false},
	} {
		if got := elasticEnrollmentReadAllowed(command.program, command.args...); got != command.permit {
			t.Errorf("unexpected access decision for %s %v", command.program, command.args)
		}
	}
}
