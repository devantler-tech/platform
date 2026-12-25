package main

import (
	"strings"
	"testing"
)

func TestRustFSReplayScopeRequiresOneExactTransferForTheArchivedPod(t *testing.T) {
	const hash = "b9c9b9797f"
	const podName = "rustfs-" + hash + "-4rxnd"
	build := func() (benchmarkResource, benchmarkResource, rustFSBackupReceipt, object, []object) {
		pod := benchmarkResource{Name: podName, Namespace: rustFSNamespace, UID: rustFSFixtureUID(11)}
		claim := benchmarkResource{Name: rustFSClaim, Namespace: rustFSNamespace, UID: rustFSFixtureUID(12)}
		parent := rustFSObject("velero.io/v1", "Backup", "velero", "offsite-fixture", 21, nil, object{"phase": "PartiallyFailed"})
		transfer := rustFSObject("velero.io/v1", "PodVolumeBackup", "velero", "offsite-fixture-child", 22,
			object{"pod": object{"name": pod.Name, "namespace": pod.Namespace, "uid": pod.UID, "kind": "Pod"},
				"volume": "data", "backupStorageLocation": "default", "uploaderType": "kopia"},
			object{"phase": "Completed", "snapshotID": strings.Repeat("a", 64), "completionTimestamp": "2026-12-12T02:20:00Z",
				"progress": object{"bytesDone": float64(4096), "totalBytes": float64(4096)}})
		meta := valueObject(transfer, "metadata")
		meta["labels"] = object{"velero.io/backup-name": "offsite-fixture", "velero.io/backup-uid": rustFSFixtureUID(21),
			"velero.io/pvc-uid": claim.UID}
		meta["annotations"] = object{"velero.io/pvc-name": claim.Name}
		meta["ownerReferences"] = []any{
			object{"apiVersion": "velero.io/v1", "kind": "Backup", "name": "offsite-fixture", "uid": rustFSFixtureUID(21), "controller": true},
		}
		receipt := rustFSBackupReceipt{Transfer: benchmarkIdentity(transfer), Parent: benchmarkIdentity(parent),
			Repository:     benchmarkResource{Name: "offsite-fixture-repo", Namespace: "velero", UID: rustFSFixtureUID(23)},
			Location:       benchmarkResource{Name: "default", Namespace: "velero", UID: rustFSFixtureUID(24)},
			RepositorySpec: strings.Repeat("b", 64), LocationSpec: strings.Repeat("c", 64),
			Snapshot: strings.Repeat("a", 64), Bytes: 4096}
		return pod, claim, receipt, parent, []object{transfer}
	}

	t.Run("qualified source", func(t *testing.T) {
		pod, claim, receipt, parent, transfers := build()
		scope, err := rustFSReplayScopeForTransfer(rustFSReplayScope{Pod: pod, Backup: receipt}, claim, parent, transfers)
		if err != nil || scope.Pod != pod || scope.TemplateHash != hash || scope.Backup != receipt {
			t.Fatalf("the stored backup did not bind the archive selector: %v", err)
		}
	})
	t.Run("qualified expanded source", func(t *testing.T) {
		pod, claim, receipt, parent, transfers := build()
		receipt.Bytes = 11 << 30
		valueObject(transfers[0], "status")["progress"] = object{"bytesDone": float64(receipt.Bytes), "totalBytes": float64(receipt.Bytes)}
		scope := rustFSReplayScope{Pod: pod, Backup: receipt}
		if _, err := rustFSReplayScopeForTransfer(scope, claim, parent, transfers); err == nil {
			t.Fatal("an archive larger than the original claim was accepted")
		}
		scope.ExpandedClaimCapacity = "20Gi"
		if _, err := rustFSReplayScopeForTransfer(scope, claim, parent, transfers); err == nil {
			t.Fatal("an expanded capacity was attributed to the retained original claim")
		}
		claim.Name = rustFSTarget
		valueObject(transfers[0], "metadata", "annotations")["velero.io/pvc-name"] = claim.Name
		observed, err := rustFSReplayScopeForTransfer(scope, claim, parent, transfers)
		if err != nil || observed.ExpandedClaimCapacity != scope.ExpandedClaimCapacity || observed.Backup != receipt {
			t.Fatalf("the expanded claim capacity was not retained with its archive: %v", err)
		}
	})
	t.Run("different archived pod UID", func(t *testing.T) {
		pod, claim, receipt, parent, transfers := build()
		valueObject(transfers[0], "spec", "pod")["uid"] = rustFSFixtureUID(99)
		if _, err := rustFSReplayScopeForTransfer(rustFSReplayScope{Pod: pod, Backup: receipt}, claim, parent, transfers); err == nil {
			t.Fatal("the replay accepted a recreated pod with the same name")
		}
	})
	t.Run("second archived pod with the same template hash", func(t *testing.T) {
		pod, claim, receipt, parent, transfers := build()
		_, _, _, _, second := build()
		meta := valueObject(second[0], "metadata")
		meta["name"], meta["uid"] = "offsite-fixture-foreign", rustFSFixtureUID(99)
		p := valueObject(second[0], "spec", "pod")
		p["name"], p["uid"] = "rustfs-"+hash+"-8ds2h", rustFSFixtureUID(98)
		if _, err := rustFSReplayScopeForTransfer(rustFSReplayScope{Pod: pod, Backup: receipt}, claim, parent, append(transfers, second[0])); err == nil {
			t.Fatal("the replay accepted a transfer from a second pod in the archived cohort")
		}
	})
	t.Run("other archive for that same pod and claim", func(t *testing.T) {
		pod, claim, receipt, parent, transfers := build()
		_, _, _, _, second := build()
		meta := valueObject(second[0], "metadata")
		meta["name"], meta["uid"] = "older-transfer", rustFSFixtureUID(97)
		meta["labels"] = object{"velero.io/backup-name": "older", "velero.io/backup-uid": rustFSFixtureUID(96), "velero.io/pvc-uid": claim.UID}
		meta["ownerReferences"] = []any{
			object{"apiVersion": "velero.io/v1", "kind": "Backup", "name": "older", "uid": rustFSFixtureUID(96), "controller": true},
		}
		if _, err := rustFSReplayScopeForTransfer(rustFSReplayScope{Pod: pod, Backup: receipt}, claim, parent, append(transfers, second[0])); err != nil {
			t.Fatalf("an independent backup should not broaden the selected restore: %v", err)
		}
	})
}
