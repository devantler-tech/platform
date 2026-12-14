package main

import (
	"fmt"
	"testing"
)

func TestDetachedV1ReplicaSnapshotBindsStoppedIndependentCopies(t *testing.T) {
	source, engine, snapshot, replicas, nodes := detachedV1ReplicaSnapshotFixture()
	result, err := bindDetachedV1ReplicaSnapshot(source, []object{engine}, snapshot, detachedFixtureSnapshot, replicas, nodes)
	if err != nil || result.Replicas != 3 || result.Layers != 1 || !retentionDigest.MatchString(result.Digest) {
		t.Fatalf("replica receipt = %+v, error = %v", result, err)
	}
	replicas[0], replicas[2] = replicas[2], replicas[0]
	unchanged, err := bindDetachedV1ReplicaSnapshot(source, []object{engine}, snapshot, detachedFixtureSnapshot, replicas, nodes)
	if err != nil || unchanged != result {
		t.Fatalf("reordering replicas changed the receipt: %+v, %v", unchanged, err)
	}
	valueObject(nodes[1], "status", "nodeInfo")["bootID"] = "dfedcba9-1111-2222-3333-0123456789ab"
	restarted, err := bindDetachedV1ReplicaSnapshot(source, []object{engine}, snapshot, detachedFixtureSnapshot, replicas, nodes)
	if err != nil || restarted.Digest == result.Digest {
		t.Fatalf("node reboot did not change the receipt: %+v, %v", restarted, err)
	}
}

func TestDetachedV1ReplicaSnapshotBindsRemovedAncestor(t *testing.T) {
	const root = "a22aa000-1111-2222-3333-0123456789ab"
	source, engine, snapshot, replicas, nodes := detachedV1ReplicaSnapshotFixture()
	snapshots := valueObject(engine, "status", "snapshots")
	valueObject(snapshots, detachedFixtureSnapshot)["parent"] = root
	valueObject(snapshot, "status")["parent"] = root
	ancestor := object{"name": root, "created": "2026-06-17T00:02:03Z", "size": "4096", "usercreated": false,
		"removed": true, "parent": "", "children": object{detachedFixtureSnapshot: true}}
	snapshots[root] = ancestor
	observe := func() (detachedV1Snapshot, error) {
		return bindDetachedV1ReplicaSnapshot(source, []object{engine}, snapshot, detachedFixtureSnapshot, replicas, nodes)
	}
	twoLayers, err := observe()
	if err != nil || twoLayers.Layers != 2 {
		t.Fatalf("snapshot receipt = %+v, error = %v", twoLayers, err)
	}
	ancestor["size"] = "8192"
	changed, err := observe()
	if err != nil || changed.Digest == twoLayers.Digest {
		t.Fatalf("ancestor change did not change the receipt: %+v, %v", changed, err)
	}
	ancestor["children"] = object{detachedFixtureSnapshot: false}
	if _, err := observe(); err == nil {
		t.Fatal("accepted a one-sided ancestry edge")
	}
	ancestor["children"] = object{detachedFixtureSnapshot: true}
	ancestor["created"] = text(valueObject(snapshots, detachedFixtureSnapshot), "created")
	ancestor["parent"] = detachedFixtureSnapshot
	valueObject(snapshots, detachedFixtureSnapshot)["children"] = object{root: true}
	if _, err := observe(); err == nil {
		t.Fatal("accepted a cyclic snapshot chain")
	}
}

func TestDetachedV1ReplicaSnapshotRefusesAmbiguousCopies(t *testing.T) {
	for _, scenario := range []struct {
		name   string
		change func(snapshot object, replicas, nodes []object)
	}{
		{"ordinary ready snapshot", func(snapshot object, _, _ []object) {
			delete(valueObject(snapshot, "metadata"), "deletionTimestamp")
		}},
		{"unrecognized snapshot error", func(snapshot object, _, _ []object) {
			valueObject(snapshot, "status")["error"] = "snapshot metadata unavailable"
		}},
		{"different image on a replica", func(_ object, replicas, _ []object) {
			valueObject(replicas[0], "spec")["image"] = "other-image"
		}},
		{"active copy service", func(_ object, replicas, _ []object) {
			valueObject(replicas[0], "status")["instanceManagerName"] = "still-running"
		}},
		{"copy relies on a backing image", func(_ object, replicas, _ []object) {
			valueObject(replicas[0], "spec")["backingImage"] = "unbound-base-image"
		}},
		{"missing copy", func(_ object, replicas, _ []object) {
			replicas[0] = nil
		}},
		{"duplicate failure domain", func(_ object, replicas, _ []object) {
			valueObject(replicas[0], "spec")["nodeID"] = text(replicas[1], "spec", "nodeID")
		}},
		{"conflicting disk", func(_ object, replicas, _ []object) {
			valueObject(replicas[0], "spec")["diskID"] = text(replicas[1], "spec", "diskID")
		}},
		{"copy directory escape", func(_ object, replicas, _ []object) {
			valueObject(replicas[0], "spec")["dataDirectoryName"] = detachedFixturePV + "-a/../../elsewhere"
		}},
		{"node not Ready", func(_ object, _, nodes []object) {
			valueObject(nodes[0], "status")["conditions"] = []any{object{"type": "Ready", "status": "False"}}
		}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			source, engine, snapshot, replicas, nodes := detachedV1ReplicaSnapshotFixture()
			scenario.change(snapshot, replicas, nodes)
			if _, err := bindDetachedV1ReplicaSnapshot(source, []object{engine}, snapshot, detachedFixtureSnapshot, replicas, nodes); err == nil {
				t.Fatal("accepted unsafe replica snapshot evidence")
			}
		})
	}
}

func TestDetachedV1SnapshotDeletionDelayRequiresNoRunningEngine(t *testing.T) {
	source, engine, snapshot, replicas, nodes := detachedV1ReplicaSnapshotFixture()
	valueObject(snapshot, "status")["error"] = fmt.Sprintf(
		"snapshot deletion delayed: volume engine %s is upgrading from image  to %s",
		text(engine, "metadata", "name"), text(engine, "spec", "image"))
	if _, err := bindDetachedV1ReplicaSnapshot(source, []object{engine}, snapshot, detachedFixtureSnapshot, replicas, nodes); err != nil {
		t.Fatal(err)
	}
	valueObject(engine, "spec")["upgradedReplicaAddressMap"] = object{"replica": "worker"}
	if _, err := bindDetachedV1ReplicaSnapshot(source, []object{engine}, snapshot, detachedFixtureSnapshot, replicas, nodes); err == nil {
		t.Fatal("snapshot deletion delay hid a pending engine upgrade")
	}
}

func detachedV1ReplicaSnapshotFixture() (detachedV1SourceObjects, object, object, []object, []object) {
	source, engine, snapshot := detachedSnapshotFixture()
	valueObject(source.volume, "spec")["numberOfReplicas"] = float64(3)
	valueObject(snapshot, "metadata")["deletionTimestamp"] = "2026-12-14T01:00:00Z"
	valueObject(engine, "spec")["image"] = "longhorn-engine:v1.13.0"
	valueObject(engine, "status", "snapshots", detachedFixtureSnapshot)["parent"] = ""
	refs := value(engine, "metadata", "ownerReferences")
	var replicas, nodes []object
	for index := 1; index <= 3; index++ {
		name := fmt.Sprintf("worker-%d", index)
		uid := func(prefix string) string { return fmt.Sprintf("%s-1111-2222-3333-%012x", prefix, index) }
		nodes = append(nodes, object{
			"apiVersion": "v1", "kind": "Node", "metadata": object{"name": name, "uid": uid("aaaaaaaa"), "resourceVersion": "47"},
			"status": object{"nodeInfo": object{"bootID": uid("bbbbbbbb")}, "conditions": []any{object{"type": "Ready", "status": "True"}}},
		})
		replicas = append(replicas, object{
			"apiVersion": "longhorn.io/v1beta2", "kind": "Replica", "metadata": object{"name": fmt.Sprintf("replica-%d", index),
				"uid": uid("cccccccc"), "resourceVersion": "47", "namespace": "longhorn-system", "ownerReferences": refs},
			"spec": object{"volumeName": detachedFixturePV, "engineName": text(engine, "metadata", "name"), "dataEngine": "v1",
				"active": true, "volumeSize": "10737418240", "desireState": "stopped", "nodeID": name, "diskID": uid("dddddddd"),
				"diskPath": "/var/lib/longhorn", "dataDirectoryName": detachedFixturePV + "-a1", "image": "longhorn-engine:v1.13.0",
				"healthyAt": "2026-12-14T00:00:00Z"},
			"status": object{"currentState": "stopped"},
		})
	}
	return source, engine, snapshot, replicas, nodes
}
