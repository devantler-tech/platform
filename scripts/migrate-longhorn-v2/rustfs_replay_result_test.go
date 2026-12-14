package main

import (
	"strings"
	"testing"
)

func TestRustFSReplayTransferBindsTheActualRestoredPayload(t *testing.T) {
	const name = rustFSReplayNamespacePrefix + "12345678901"
	const completed = "2026-12-12T02:20:00Z"
	scope := rustFSReplayFixtureScope()
	pod := benchmarkResource{Name: scope.Pod.Name, Namespace: name, UID: rustFSFixtureUID(52)}
	claim := benchmarkResource{Name: rustFSReplayClaim, Namespace: name, UID: rustFSFixtureUID(53)}
	restore := rustFSObject("velero.io/v1", "Restore", "velero", name, 51, nil,
		object{"phase": "Completed", "completionTimestamp": completed})
	build := func() object {
		parent := benchmarkIdentity(restore)
		transfer := rustFSObject("velero.io/v1", "PodVolumeRestore", "velero", name+"-child", 54,
			object{"pod": object{"name": pod.Name, "namespace": pod.Namespace, "uid": pod.UID, "kind": "Pod"},
				"volume": "data", "backupStorageLocation": "default", "uploaderType": "kopia",
				"sourceNamespace": rustFSNamespace, "snapshotID": scope.Backup.Snapshot, "snapshotSize": float64(scope.Backup.Bytes)},
			object{"phase": "Completed", "completionTimestamp": completed,
				"progress": object{"bytesDone": float64(scope.Backup.Bytes), "totalBytes": float64(scope.Backup.Bytes)}})
		meta := valueObject(transfer, "metadata")
		meta["labels"] = object{"velero.io/restore-name": parent.Name, "velero.io/restore-uid": parent.UID,
			"velero.io/pod-uid": pod.UID, "velero.io/pvc-uid": claim.UID}
		meta["ownerReferences"] = []any{
			object{"apiVersion": "velero.io/v1", "kind": "Restore", "name": parent.Name, "uid": parent.UID, "controller": true},
		}
		return transfer
	}
	good := build()
	id, err := rustFSReplayTransfer(restore, pod, claim, scope, []object{good})
	if err != nil || id != benchmarkIdentity(good) {
		t.Fatalf("the exact recovery receipt should pass: %v", err)
	}
	for _, tt := range []struct {
		name   string
		change func(object)
	}{
		{"wrong snapshot", func(t object) { valueObject(t, "spec")["snapshotID"] = strings.Repeat("c", 64) }},
		{"wrong scratch claim", func(t object) { valueObject(t, "metadata", "labels")["velero.io/pvc-uid"] = rustFSFixtureUID(93) }},
		{"wrong attempt", func(t object) { valueObject(t, "metadata", "labels")["velero.io/restore-uid"] = rustFSFixtureUID(92) }},
		{"partial payload", func(t object) { valueObject(t, "status", "progress")["bytesDone"] = float64(61) }},
		{"wrong backup namespace", func(t object) { valueObject(t, "spec")["sourceNamespace"] = "elsewhere" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			transfer := build()
			tt.change(transfer)
			if _, err := rustFSReplayTransfer(restore, pod, claim, scope, []object{transfer}); err == nil {
				t.Fatal("an unrelated or incomplete restore was accepted")
			}
		})
	}
	duplicate := build()
	meta := valueObject(duplicate, "metadata")
	meta["name"], meta["uid"] = name+"-second", rustFSFixtureUID(56)
	if _, err := rustFSReplayTransfer(restore, pod, claim, scope, []object{good, duplicate}); err == nil {
		t.Fatal("a second transfer was accepted for the same restore")
	}
	t.Run("expanded archive fits its scratch claim", func(t *testing.T) {
		scope.ExpandedClaimCapacity = rustFSExpandedSize
		scope.Backup.Bytes = 13 * recoveryGiB
		transfer := build()
		id, err := rustFSReplayTransfer(restore, pod, claim, scope, []object{transfer})
		if err != nil || id != benchmarkIdentity(transfer) {
			t.Fatalf("the completed 13 GiB restore should pass: %v", err)
		}
		progress := valueObject(transfer, "status", "progress")
		progress["bytesDone"], progress["totalBytes"] = float64(15*recoveryGiB+1), float64(15*recoveryGiB+1)
		if _, err := rustFSReplayTransfer(restore, pod, claim, scope, []object{transfer}); err == nil {
			t.Fatal("a restore larger than its 15 GiB scratch claim was accepted")
		}
	})
}
