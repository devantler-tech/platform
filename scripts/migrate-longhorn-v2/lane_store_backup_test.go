package main

import (
	"reflect"
	"strings"
	"testing"
)

func TestLaneStoreBackupPolicySkipsScratchAndRefusesSnapshotCreation(t *testing.T) {
	const policy = `version: v1
volumePolicies:
- conditions:
    storageClass: [longhorn]
  action:
    type: fs-backup
- conditions:
    volumeTypes: [emptyDir]
  action:
    type: skip
`
	if !laneStoreBackupPolicyAllowsFilesystem(policy) {
		t.Fatal("the current filesystem backup policy was refused")
	}
	for _, mutated := range []string{
		strings.Replace(policy, "fs-backup", "snapshot", 1),
		strings.Replace(policy, "storageClass: [longhorn]", "volumeTypes: [emptyDir]", 1),
		strings.Replace(policy, "volumeTypes: [emptyDir]", "volumeTypes: [configmap]", 1),
	} {
		if laneStoreBackupPolicyAllowsFilesystem(mutated) {
			t.Fatal("a wider or incomplete policy bypassed qualification")
		}
	}
}

func TestLaneStoreBackupTargetsTheCurrentStoreAndNoOtherResources(t *testing.T) {
	b := laneStoreBackupAsset("71234567890", "0123456789abcdef0123456789abcdef01234567", "digest")
	s := valueObject(b, "spec")
	if !reflect.DeepEqual(s["includedNamespaces"], []any{laneStoreNamespace}) ||
		!reflect.DeepEqual(s["includedResources"], []any{"pods", "persistentvolumeclaims"}) ||
		!reflect.DeepEqual(value(s, "labelSelector", "matchLabels"), object{"app.kubernetes.io/name": laneStoreName}) ||
		value(s, "includeClusterResources") != false || value(s, "snapshotVolumes") != false || value(s, "snapshotMoveData") != false ||
		value(s, "defaultVolumesToFsBackup") != true || text(s, "resourcePolicy", "name") != laneStoreBackupPolicy {
		t.Fatal("the backup could include other workloads or a different storage path")
	}
	meta := valueObject(b, "metadata")
	meta["uid"], meta["resourceVersion"] = "a0000000-0000-0000-0000-000000000001", "4"
	wanted := laneStoreBackupAsset("71234567890", "0123456789abcdef0123456789abcdef01234567", "digest")
	if !laneStoreBackupMatches(b, wanted) {
		t.Fatal("the exact backup was refused")
	}
	s["hooks"] = object{"resources": []any{"foreign"}}
	if laneStoreBackupMatches(b, wanted) {
		t.Fatal("an added backup hook was accepted")
	}
}

func TestLaneStoreBackupBindsTheExactCompletedSnapshot(t *testing.T) {
	const claimUID = "a0000000-0000-0000-0000-000000000001"
	const podUID = "a0000000-0000-0000-0000-000000000002"
	const backupUID = "a0000000-0000-0000-0000-000000000003"
	const transferUID = "a0000000-0000-0000-0000-000000000004"
	const podName = "lane-store-123abc-vx2fg"
	const backupName = "lane-store-v1-71234567890"
	const claimNS = "agentic-engineer"
	const snapshotID = "0123456789abcdef0123456789abcdef"
	const completed = "2026-12-05T04:14:00Z"
	backup := object{
		"apiVersion": "velero.io/v1", "kind": "Backup",
		"metadata": object{"uid": backupUID, "name": backupName, "namespace": "velero", "resourceVersion": "11"},
		"spec":     object{"storageLocation": "default"},
		"status":   object{"phase": "Completed", "completionTimestamp": completed},
	}
	claim := object{"metadata": object{"uid": claimUID, "namespace": claimNS, "name": "lane-store"}}
	pod := object{"metadata": object{"uid": podUID, "namespace": claimNS, "name": podName}}
	transfer := func() object {
		return object{
			"apiVersion": "velero.io/v1", "kind": "PodVolumeBackup",
			"metadata": object{
				"uid": transferUID, "name": backupName + "-pxcqp", "namespace": "velero", "resourceVersion": "12",
				"ownerReferences": []any{object{
					"apiVersion": "velero.io/v1", "kind": "Backup", "name": backupName, "uid": backupUID, "controller": true,
				}},
			},
			"spec": object{
				"uploaderType": "kopia", "backupStorageLocation": "default", "volume": "data",
				"pod": object{"kind": "Pod", "namespace": claimNS, "name": podName, "uid": podUID},
				"tags": object{"backup": backupName, "backup-uid": backupUID, "ns": claimNS, "pod": podName,
					"pod-uid": podUID, "pvc-uid": claimUID, "volume": "data"},
			},
			"status": object{"phase": "Completed", "snapshotID": snapshotID, "completionTimestamp": completed,
				"progress": object{"bytesDone": float64(28896806), "totalBytes": float64(28896806)}},
		}
	}
	snapshot, err := laneStoreCompletedSnapshot(backup, claim, pod, []object{transfer()})
	if err != nil || snapshot != snapshotID {
		t.Fatal("the complete exact transfer did not yield its snapshot")
	}
	for name, replace := range map[string]func(object){
		"foreign claim": func(t object) {
			valueObject(t, "spec", "tags")["pvc-uid"] = podUID
		},
		"missing byte accounting": func(t object) {
			delete(valueObject(t, "status", "progress"), "totalBytes")
		},
		"foreign backup": func(t object) {
			valueObject(t, "spec", "tags")["backup-uid"] = transferUID
		},
		"wrong volume": func(t object) {
			valueObject(t, "spec")["volume"] = "htpasswd"
		},
	} {
		t.Run(name, func(t *testing.T) {
			candidate := transfer()
			replace(candidate)
			if _, err := laneStoreCompletedSnapshot(backup, claim, pod, []object{candidate}); err == nil {
				t.Fatal("an unbound transfer was accepted")
			}
		})
	}
	if _, err := laneStoreCompletedSnapshot(backup, claim, pod, []object{transfer(), transfer()}); err == nil {
		t.Fatal("ambiguous data transfers were accepted")
	}
	valueObject(backup, "status")["warnings"] = float64(1)
	if _, err := laneStoreCompletedSnapshot(backup, claim, pod, []object{transfer()}); err == nil {
		t.Fatal("the parent backup has a warning")
	}
}
