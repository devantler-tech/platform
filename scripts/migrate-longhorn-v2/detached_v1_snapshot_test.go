package main

import (
	"errors"
	"testing"
)

const detachedFixtureSnapshot = "snapshot-e7f1a32b-3870-4ce8-a32b-923da6836942"

func detachedSnapshotFixture() (detachedV1SourceObjects, object, object) {
	const api, namespace = "longhorn.io/v1beta2", "longhorn-system"
	const created = "2026-06-17T01:02:03Z"
	f := detachedFixture()
	valueObject(f.pv, "spec")["volumeMode"] = "Filesystem"
	valueObject(f.volume, "spec")["encrypted"] = false
	refs := []any{object{"apiVersion": api, "kind": "Volume", "name": detachedFixturePV, "uid": text(f.volume, "metadata", "uid")}}
	engine := object{
		"apiVersion": api, "kind": "Engine",
		"metadata": object{"name": "historical-engine", "namespace": namespace, "uid": "fedcba98-1111-2222-3333-0123456789ab", "resourceVersion": "42", "ownerReferences": refs},
		"spec":     object{"volumeName": detachedFixturePV, "active": true, "dataEngine": "v1", "desireState": "stopped"},
		"status": object{"currentState": "stopped", "snapshots": object{
			detachedFixtureSnapshot: object{"name": detachedFixtureSnapshot, "created": created, "size": "4096", "usercreated": true, "removed": false},
		}},
	}
	snapshot := object{
		"apiVersion": api, "kind": "Snapshot",
		"metadata": object{"name": detachedFixtureSnapshot, "namespace": namespace, "uid": "12345678-4321-1234-9876-fedcba987654", "resourceVersion": "42", "ownerReferences": refs},
		"spec":     object{"volume": detachedFixturePV},
		"status": object{"readyToUse": true, "userCreated": true, "markRemoved": false,
			"creationTime": created, "size": float64(4096), "restoreSize": float64(10 << 30)},
	}
	return detachedV1SourceObjects{pv: f.pv, claim: f.claim, volume: f.volume, tickets: f.tickets,
		pods: f.pods, attachments: f.attachments}, engine, snapshot
}

func TestDetachedV1SnapshotBindsTheExactPoint(t *testing.T) {
	source, engine, snapshot := detachedSnapshotFixture()
	result, err := bindDetachedV1Snapshot(source, []object{engine}, snapshot, detachedFixtureSnapshot)
	if err != nil || result.Phase != "Bound" || result.Bytes != 10<<30 || result.Encrypted ||
		!retentionDigest.MatchString(result.Digest) {
		t.Fatalf("snapshot receipt = %+v, error = %v", result, err)
	}
	valueObject(snapshot, "status")["checksum"] = "changed-checksum"
	rechecked, err := bindDetachedV1Snapshot(source, []object{engine}, snapshot, detachedFixtureSnapshot)
	if err != nil || rechecked.Digest == result.Digest {
		t.Fatalf("snapshot checksum change did not change the receipt: %v", err)
	}
}

func TestDetachedV1SnapshotRefusesAnUnsafeSource(t *testing.T) {
	for _, scenario := range []struct {
		name   string
		change func(source *detachedV1SourceObjects, engine, snapshot object)
		want   error
	}{
		{"pending deletion", func(_ *detachedV1SourceObjects, _, snapshot object) {
			valueObject(snapshot, "metadata")["deletionTimestamp"] = "2026-12-14T01:00:00Z"
		}, errDetachedV1SnapshotDeleting},
		{"removed snapshot", func(_ *detachedV1SourceObjects, _, snapshot object) {
			valueObject(snapshot, "status")["markRemoved"] = true
		}, errDetachedV1SnapshotDeleting},
		{"different snapshot owner", func(_ *detachedV1SourceObjects, _, snapshot object) {
			delete(valueObject(snapshot, "metadata"), "ownerReferences")
		}, errDetachedV1Snapshot},
		{"nonmatching snapshot timestamp", func(_ *detachedV1SourceObjects, _, snapshot object) {
			valueObject(snapshot, "status")["creationTime"] = "2026-12-14T01:00:00Z"
		}, errDetachedV1Snapshot},
		{"snapshot no longer reported", func(_ *detachedV1SourceObjects, engine, _ object) {
			delete(valueObject(engine, "status", "snapshots"), detachedFixtureSnapshot)
		}, errDetachedV1Snapshot},
		{"running engine", func(_ *detachedV1SourceObjects, engine, _ object) {
			valueObject(engine, "status")["currentState"] = "running"
		}, errDetachedV1Snapshot},
		{"incorrect restore size", func(_ *detachedV1SourceObjects, _, snapshot object) {
			valueObject(snapshot, "status")["restoreSize"] = float64(1 << 30)
		}, errDetachedV1Snapshot},
		{"unknown encryption state", func(source *detachedV1SourceObjects, _, _ object) {
			delete(valueObject(source.volume, "spec"), "encrypted")
		}, errDetachedV1Snapshot},
		{"mounted original", func(source *detachedV1SourceObjects, _, _ object) {
			source.pods = []object{{"spec": object{"volumes": []any{object{
				"persistentVolumeClaim": object{"claimName": "original"},
			}}}}}
		}, errDetachedV1Source},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			source, engine, snapshot := detachedSnapshotFixture()
			scenario.change(&source, engine, snapshot)
			if _, err := bindDetachedV1Snapshot(source, []object{engine}, snapshot, detachedFixtureSnapshot); !errors.Is(err, scenario.want) {
				t.Fatalf("snapshot qualification error = %v, want %v", err, scenario.want)
			}
		})
	}
}

func TestDetachedV1SnapshotAcceptsOnlyTheProtectedExactPoint(t *testing.T) {
	env := dispatchFixture()
	env["LONGHORN_V2_OPERATION"] = detachedV1SnapshotOperation
	env["LONGHORN_V2_CONFIRM"] = detachedV1SnapshotOperation + ":" + detachedFixturePV + ":" + detachedFixtureSnapshot
	env["LONGHORN_V2_NODE"] = ""
	get := func(key string) string { return env[key] }
	pv, point, err := authorizeDetachedV1Snapshot(get)
	if err != nil || pv != detachedFixturePV || point != detachedFixtureSnapshot {
		t.Fatalf("qualification input = %s/%s, %v", pv, point, err)
	}
	env["LONGHORN_V2_OPERATION"] = detachedV1ReplicaSnapshotOperation
	if _, _, err := authorizeDetachedV1Snapshot(get); err == nil {
		t.Fatal("normal snapshot confirmation authorized the replica operation")
	}
	env["LONGHORN_V2_CONFIRM"] = detachedV1ReplicaSnapshotOperation + ":" + detachedFixturePV + ":" + detachedFixtureSnapshot
	if _, _, err := authorizeDetachedV1Snapshot(get); err != nil {
		t.Fatal(err)
	}
	env["LONGHORN_V2_OPERATION"] = detachedV1SnapshotOperation
	env["LONGHORN_V2_CONFIRM"] = detachedV1SnapshotOperation + ":" + detachedFixturePV + ":volume-head"
	if _, _, err := authorizeDetachedV1Snapshot(get); err == nil {
		t.Fatal("the current volume head was accepted as an exact historical point")
	}
}
