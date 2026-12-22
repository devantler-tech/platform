package main

import (
	"fmt"
	"slices"
	"testing"
)

// v2ReadinessFixture keeps original V1 replicas on permanent workers while
// independent temporary disks supply the prospective V2 storage.
func v2ReadinessFixture() (inventory, []object) {
	return v2ReadinessFixtureForRoute(false)
}

// v2ReadinessFixtureForRoute can represent the superseded original-disk route
// solely to prove that it cannot satisfy temporary-only activation admission.
func v2ReadinessFixtureForRoute(legacy bool) (inventory, []object) {
	s := evacuatedFixture()
	s.nodes = capacityFixture()
	old := []string{"storage-1", "storage-2", "storage-3"}
	v1Nodes := []string{"prod-worker-1", "prod-worker-2", "prod-worker-3"}
	if legacy {
		v1Nodes = []string{"prod-worker-3", text(s.nodes[3], "metadata", "name"), text(s.nodes[4], "metadata", "name")}
	}
	for i, name := range v1Nodes {
		s.storageNodes[i]["metadata"].(object)["name"] = name
		for _, r := range s.replicas {
			if text(r, "spec", "nodeID") == old[i] {
				r["spec"].(object)["nodeID"] = name
			}
		}
	}
	for _, n := range s.nodes[:6] {
		n["status"].(object)["allocatable"].(object)["cpu"] = "8"
		role := text(n, "metadata", "labels", migrationPoolLabel)
		if legacy && (text(n, "metadata", "name") == "prod-worker-3" || role == "v1") || !legacy && role == "" {
			continue
		}
		lh := resource(text(n, "metadata", "name"))
		lh["spec"] = object{"disks": blockDisksFor(temporaryRawID("temporary-" + role + "-1")), "allowScheduling": true, "evictionRequested": false, "instanceManagerCPURequest": float64(0)}
		lh["status"] = object{"conditions": readyConditions(), "diskStatus": object{"longhorn-v2": object{"diskUUID": "raw-" + text(n, "metadata", "name"), "conditions": readyConditions()}}}
		s.storageNodes = append(s.storageNodes, lh)
	}
	managers := []object{}
	for i, n := range s.nodes[:6] {
		im := resource(fmt.Sprintf("im-%d", i))
		im["metadata"].(object)["namespace"] = "longhorn-system"
		im["spec"] = object{"nodeID": text(n, "metadata", "name"), "dataEngine": "v2", "type": "aio", "image": runtimeStockImage}
		im["status"] = object{"currentState": "running"}
		managers = append(managers, im)
		p := resource(text(im, "metadata", "name"))
		p["metadata"].(object)["namespace"] = "longhorn-system"
		p["metadata"].(object)["ownerReferences"] = []any{object{"apiVersion": "longhorn.io/v1beta2", "kind": "InstanceManager", "name": text(im, "metadata", "name"), "uid": text(im, "metadata", "uid"), "controller": true}}
		p["spec"] = object{"nodeName": text(n, "metadata", "name"), "containers": []any{object{"name": "instance-manager", "image": text(im, "spec", "image"),
			"args":      []any{"start-spdk-tgt", "--spdk-cpumask", "0x3", "--spdk-core-number", "0", "--spdk-memory-size", "2048", "--longhorn-control-path", "/var/lib/longhorn", "--enable-spdk", "daemon", "--spdk-enabled", "--enable-irq-affinity", "--enable-workqueue-affinity", "--enable-rps"},
			"resources": object{"requests": object{"cpu": "2"}, "limits": object{"cpu": "4", "hugepages-2Mi": "2Gi"}}}}}
		p["status"] = object{"phase": "Running", "conditions": readyConditions()}
		s.pods = append(s.pods, p)
	}
	return s, managers
}

// Raw storage on original workers cannot borrow the temporary-route authority.
func TestV2RuntimeRejectsTheEarlierRebuiltPermanentWorkerRoute(t *testing.T) {
	pools, err := configuredMigrationPools(poolConfigFixture())
	if err != nil {
		t.Fatal(err)
	}
	s, managers := v2ReadinessFixtureForRoute(true)
	if verifyV2Runtime(s, managers, pools, runtimeStockImage) == nil {
		t.Fatal("the temporary-only route accepted raw storage on original workers")
	}
}

func TestV2RuntimeRequiresAnExactBindingForTheRetainedReserve(t *testing.T) {
	pools, err := configuredMigrationPools(poolConfigFixture())
	if err != nil {
		t.Fatal(err)
	}
	s, managers := v2ReadinessFixture()
	var owner object
	for _, node := range s.nodes {
		if text(node, "metadata", "labels", migrationPoolLabel) == "v2" {
			owner = node
			break
		}
	}
	node := text(owner, "metadata", "name")
	storage, err := indexed(s.storageNodes)
	if err != nil || node == "" {
		t.Fatal("the fixture needs the retained-layout storage worker")
	}
	lh := storage[node]
	spec := valueObject(lh, "spec", "disks")
	statuses := valueObject(lh, "status", "diskStatus")
	disk := blockDisks()["longhorn-v2"].(object)
	spec["longhorn-v2-retained"] = disk
	primary := valueObject(lh, "status", "diskStatus", "longhorn-v2")
	primary["instanceManagerName"] = "manager-for-retained-worker"
	statuses["longhorn-v2-retained"] = object{
		"diskUUID": "retained-disk", "diskPath": text(disk, "path"), "diskType": "block", "diskDriver": "aio",
		"instanceManagerName": "manager-for-retained-worker",
		"conditions":          []any{object{"type": "Ready", "status": "True"}, object{"type": "Schedulable", "status": "True"}},
	}
	if verifyV2Runtime(s, managers, pools, runtimeStockImage) == nil {
		t.Fatal("an additional disk was accepted without a verified binding")
	}
	binding := cnpgRecoveryDiskBinding{Selection: temporaryReserveSelection, Node: node, NodeUID: text(lh, "metadata", "uid"),
		DiskUUID: "retained-disk", InstanceManager: "manager-for-retained-worker", DiskName: "longhorn-v2-retained"}
	s.reserve = &binding
	if err := verifyV2Runtime(s, managers, pools, runtimeStockImage); err != nil {
		t.Fatal("the exact bound reserve was rejected", err)
	}
	status := statuses["longhorn-v2-retained"].(object)
	status["conditions"] = []any{object{"type": "Ready", "status": "True"}, object{"type": "Schedulable", "status": "False", "reason": "DiskPressure"}}
	if err := verifyV2Runtime(s, managers, pools, runtimeStockImage); err != nil {
		t.Fatal("a healthy reserve carrying existing copies was rejected under disk pressure", err)
	}
	// A closed reserve stays part of the runtime only while its replicas match.
	disk["allowScheduling"] = false
	replica := object{"apiVersion": "longhorn.io/v1beta2", "kind": "Replica",
		"metadata": object{"name": "retained-replica", "namespace": "longhorn-system",
			"uid": "12345678-1234-4234-8234-000000000001", "resourceVersion": "1"},
		"spec": object{"nodeID": node, "diskID": binding.DiskUUID, "diskPath": text(disk, "path"),
			"dataEngine": "v2", "volumeSize": "1073741824", "healthyAt": "2026-11-28T00:00:00Z"}}
	status["storageMaximum"], status["storageScheduled"] = float64(96*recoveryGiB), float64(recoveryGiB)
	status["scheduledReplica"] = object{"retained-replica": float64(recoveryGiB)}
	replicas := s.replicas
	s.replicas = append(slices.Clone(replicas), replica)
	if err := verifyV2Runtime(s, managers, pools, runtimeStockImage); err != nil {
		t.Fatal("a closed reserve with an exact replica ledger was rejected", err)
	}
	status["scheduledReplica"] = object{"another-replica": float64(recoveryGiB)}
	if verifyV2Runtime(s, managers, pools, runtimeStockImage) == nil {
		t.Fatal("a closed reserve was accepted with a ledger that does not match its replicas")
	}
	s.replicas = replicas
	status["storageScheduled"], status["scheduledReplica"] = float64(0), object{}
	disk["allowScheduling"] = true
	status["diskUUID"] = primary["diskUUID"]
	if verifyV2Runtime(s, managers, pools, runtimeStockImage) == nil {
		t.Fatal("the reserve reused the primary disk identity")
	}
	status["diskUUID"] = binding.DiskUUID
	status["diskPath"] = "/dev/another-path"
	if verifyV2Runtime(s, managers, pools, runtimeStockImage) == nil {
		t.Fatal("a different raw mapper was accepted")
	}
}

func TestV2RuntimeRequiresTheAttachedDiskBindingOnItsOriginalWorker(t *testing.T) {
	pools, err := configuredMigrationPools(poolConfigFixture())
	if err != nil {
		t.Fatal(err)
	}
	s, managers := v2ReadinessFixture()
	i := slices.IndexFunc(s.nodes, func(node object) bool {
		return text(node, "metadata", "labels", migrationPoolLabel) == "v1"
	})
	if i < 0 {
		t.Fatal("the runtime fixture has no V1-born worker")
	}
	worker := text(s.nodes[i], "metadata", "name")
	storage, err := indexed(s.storageNodes)
	if err != nil {
		t.Fatal(err)
	}
	node := storage[worker]
	const manager, diskUUID = "manager-for-attached-worker", "bound-attached-disk"
	spec := attachedRegistrationDiskSpec(false)
	valueObject(node, "spec", "disks")[temporaryAttachedDiskName] = spec
	statuses := valueObject(node, "status", "diskStatus")
	valueObject(statuses, "longhorn-v2")["instanceManagerName"] = manager
	statuses[temporaryAttachedDiskName] = object{"diskUUID": diskUUID, "diskPath": text(spec, "path"),
		"diskType": "block", "diskDriver": "aio", "instanceManagerName": manager, "conditions": readyConditions(),
		"storageMaximum": float64(55 * recoveryGiB), "storageScheduled": float64(0), "scheduledReplica": object{}}
	if verifyV2Runtime(s, managers, pools, runtimeStockImage) == nil {
		t.Fatal("an unbound attached disk qualified")
	}
	binding := cnpgRecoveryDiskBinding{Selection: "temporary-v1-1", Node: worker, NodeUID: text(node, "metadata", "uid"),
		DiskName: temporaryAttachedDiskName, DiskUUID: diskUUID, InstanceManager: manager}
	s.attached = map[string]cnpgRecoveryDiskBinding{worker: binding}
	if err := verifyV2Runtime(s, managers, pools, runtimeStockImage); err != nil {
		t.Fatal("the exact held attached disk did not qualify", err)
	}
	binding.DiskUUID = text(statuses, "longhorn-v2", "diskUUID")
	valueObject(statuses, temporaryAttachedDiskName)["diskUUID"] = binding.DiskUUID
	s.attached[worker] = binding
	if verifyV2Runtime(s, managers, pools, runtimeStockImage) == nil {
		t.Fatal("the new disk duplicated the primary disk UID")
	}
}

// Ready disk identities, original redundancy and effective SPDK ownership,
// executable arguments and reservations are all required for storage readiness.
func TestV2RuntimeRequiresRealRawDisksAndReservedReactors(t *testing.T) {
	pools, err := configuredMigrationPools(poolConfigFixture())
	if err != nil {
		t.Fatal(err)
	}
	s, managers := v2ReadinessFixture()
	if err = verifyV2Runtime(s, managers, pools, runtimeStockImage); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*inventory, *[]object){
		"unrebuilt disk":     func(s *inventory, _ *[]object) { s.storageNodes[3]["spec"].(object)["disks"] = object{} },
		"raw disk not ready": func(s *inventory, _ *[]object) { s.storageNodes[3]["status"].(object)["diskStatus"] = object{} },
		"raw disk identity reused": func(s *inventory, _ *[]object) {
			s.storageNodes[4]["status"].(object)["diskStatus"].(object)["longhorn-v2"].(object)["diskUUID"] = text(s.storageNodes[3], "status", "diskStatus", "longhorn-v2", "diskUUID")
		},
		"retained copy lost":         func(s *inventory, _ *[]object) { s.replicas[3]["spec"].(object)["healthyAt"] = "" },
		"client manager missing":     func(_ *inventory, m *[]object) { *m = (*m)[1:] },
		"client manager not running": func(_ *inventory, m *[]object) { (*m)[2]["status"].(object)["currentState"] = "starting" },
		"manager pod unready":        func(s *inventory, _ *[]object) { s.pods[0]["status"].(object)["conditions"] = []any{} },
		"manager type replaced":      func(_ *inventory, m *[]object) { (*m)[0]["spec"].(object)["type"] = "engine" },
		"manager deletion pending": func(_ *inventory, m *[]object) {
			(*m)[0]["metadata"].(object)["deletionTimestamp"] = "2026-11-03T09:00:00Z"
		},
		"manager identity missing": func(_ *inventory, m *[]object) { delete((*m)[0]["metadata"].(object), "uid") },
		"foreign manager pod":      func(s *inventory, _ *[]object) { s.pods[0]["metadata"].(object)["ownerReferences"] = []any{} },
		"entrypoint overridden": func(s *inventory, _ *[]object) {
			value(s.pods[0], "spec", "containers").([]any)[0].(object)["command"] = []any{"/bin/true"}
		},
		"SPDK bootstrap absent": func(s *inventory, _ *[]object) {
			value(s.pods[0], "spec", "containers").([]any)[0].(object)["args"].([]any)[0] = "daemon"
		},
		"SPDK launch disabled": func(s *inventory, _ *[]object) {
			value(s.pods[0], "spec", "containers").([]any)[0].(object)["args"].([]any)[7] = "--debug"
		},
		"V2 daemon disabled": func(s *inventory, _ *[]object) {
			value(s.pods[0], "spec", "containers").([]any)[0].(object)["args"].([]any)[9] = "--debug"
		},
		"insufficient cpu": func(s *inventory, _ *[]object) {
			value(s.pods[0], "spec", "containers").([]any)[0].(object)["resources"].(object)["requests"] = object{"cpu": "480m"}
		},
		"reactors consume whole cpu limit": func(s *inventory, _ *[]object) {
			value(s.pods[0], "spec", "containers").([]any)[0].(object)["resources"].(object)["limits"].(object)["cpu"] = "2"
		},
		"hugepages not reserved": func(s *inventory, _ *[]object) {
			value(s.pods[0], "spec", "containers").([]any)[0].(object)["resources"].(object)["limits"] = object{"hugepages-2Mi": "0"}
		},
		"one busy reactor": func(s *inventory, _ *[]object) {
			value(s.pods[0], "spec", "containers").([]any)[0].(object)["args"].([]any)[2] = "0x1"
		},
		"cpu isolation missing": func(s *inventory, _ *[]object) {
			c := value(s.pods[0], "spec", "containers").([]any)[0].(object)
			c["args"] = c["args"].([]any)[:7]
		},
		"node pressured": func(s *inventory, _ *[]object) { s.nodes[0]["status"].(object)["conditions"] = readyConditions() },
		"raw cpu override": func(s *inventory, _ *[]object) {
			s.storageNodes[3]["spec"].(object)["instanceManagerCPURequest"] = float64(480)
		},
		"raw eviction status missing": func(s *inventory, _ *[]object) {
			delete(s.storageNodes[3]["spec"].(object), "evictionRequested")
		},
		"matching but unreviewed image": func(s *inventory, m *[]object) {
			(*m)[0]["spec"].(object)["image"] = "example.invalid/foreign:latest"
			value(s.pods[0], "spec", "containers").([]any)[0].(object)["image"] = "example.invalid/foreign:latest"
		},
		"interrupt mode assignment": func(s *inventory, _ *[]object) {
			c := value(s.pods[0], "spec", "containers").([]any)[0].(object)
			c["args"] = append(c["args"].([]any), "--spdk-interrupt-mode=true")
		},
		"hugepage bypass assignment": func(s *inventory, _ *[]object) {
			c := value(s.pods[0], "spec", "containers").([]any)[0].(object)
			c["args"] = append(c["args"].([]any), "--spdk-no-hugepage=true")
		},
		"isolation disabled by later assignment": func(s *inventory, _ *[]object) {
			c := value(s.pods[0], "spec", "containers").([]any)[0].(object)
			c["args"] = append(c["args"].([]any), "--enable-irq-affinity=false")
		},
		"unknown extra manager engine": func(_ *inventory, m *[]object) {
			im := resource("unknown-engine")
			im["spec"] = object{"dataEngine": "v3"}
			*m = append(*m, im)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, m := v2ReadinessFixture()
			change(&s, &m)
			if verifyV2Runtime(s, m, pools, runtimeStockImage) == nil {
				t.Fatal("V2 canary admitted without its real runtime prerequisites")
			}
		})
	}
}

func TestV2ClientsAcceptTheEquivalentStockImageReferences(t *testing.T) {
	pools, err := configuredMigrationPools(poolConfigFixture())
	if err != nil {
		t.Fatal(err)
	}
	const unqualified = "longhornio/longhorn-instance-manager:v1.13.0"
	for _, images := range []struct{ manager, pod string }{
		{unqualified, unqualified},
		{runtimeStockImage, unqualified},
		{unqualified, runtimeStockImage},
	} {
		s, managers := v2ReadinessFixture()
		valueObject(managers[0], "spec")["image"] = images.manager
		value(s.pods[0], "spec", "containers").([]any)[0].(object)["image"] = images.pod
		if err := verifyV2Clients(s, managers, pools, v2ManagerImage); err != nil {
			t.Errorf("stock manager %q and pod %q: %v", images.manager, images.pod, err)
		}
	}
}

func TestV2ClientsRejectOverridesToTheVerifiedIsolation(t *testing.T) {
	pools, err := configuredMigrationPools(poolConfigFixture())
	if err != nil {
		t.Fatal(err)
	}
	for name, suffix := range map[string][]any{
		"mask alias":              {"-m", "0xf"},
		"core count alias":        {"-c", "4"},
		"control path assignment": {"--longhorn-control-path=/other"},
		"second control path":     {"--longhorn-control-path", "/other"},
		"missing control path":    nil,
	} {
		t.Run(name, func(t *testing.T) {
			s, managers := v2ReadinessFixture()
			container := value(s.pods[0], "spec", "containers").([]any)[0].(object)
			args := container["args"].([]any)
			if suffix == nil {
				for i, arg := range args {
					if arg == "--longhorn-control-path" {
						args = append(args[:i], args[i+2:]...)
						break
					}
				}
			}
			container["args"] = append(args, suffix...)
			if err := verifyV2Clients(s, managers, pools, v2ManagerImage); err == nil {
				t.Fatal("a client with an unqualified CPU isolation configuration was accepted")
			}
		})
	}
}
