package main

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"
)

func TestLatestKubescapeArchiveNeverFallsBackFromAmbiguousNewestTransfer(t *testing.T) {
	now := time.Date(2026, 12, 15, 14, 0, 0, 0, time.UTC)
	pod, _, _, _, _ := kubescapeReplayAssetsFixture()
	serving := kubescapeServingStorage{Pod: pod, Claim: benchmarkResource{
		Name: kubescapeServingClaim, Namespace: kubescapeReplayNamespace, UID: rustFSFixtureUID(61),
	}}
	parent := func(name string, id int, starts time.Time) object {
		return rustFSObject("velero.io/v1", "Backup", "velero", name, id,
			object{"storageLocation": "default"},
			object{"phase": "Completed", "startTimestamp": starts.Format(time.RFC3339)})
	}
	child := func(owner object, name string, id int) object {
		o := rustFSObject("velero.io/v1", "PodVolumeBackup", "velero", name, id, object{"pod": object{
			"kind": "Pod", "namespace": serving.Pod.Namespace, "name": serving.Pod.Name, "uid": serving.Pod.UID,
		}}, nil)
		valueObject(o, "metadata")["labels"] = object{
			"velero.io/backup-name": text(owner, "metadata", "name"), "velero.io/backup-uid": text(owner, "metadata", "uid"),
			"velero.io/pvc-uid": serving.Claim.UID,
		}
		return o
	}
	old := parent("daily-old", 62, now.Add(-24*time.Hour))
	newer := parent("daily-new", 63, now.Add(-12*time.Hour))
	oldCopy := child(old, "old-data", 64)
	newCopy := child(newer, "new-data", 65)
	duplicate := child(newer, "duplicate-data", 66)
	tied := parent("daily-tied", 67, now.Add(-12*time.Hour))

	for _, test := range []struct {
		name      string
		parents   []object
		transfers []object
		want      benchmarkResource
	}{
		{"newest native transfer", []object{newer, old}, []object{oldCopy, newCopy}, benchmarkIdentity(newCopy)},
		{"no fallback from duplicate", []object{newer, old}, []object{oldCopy, newCopy, duplicate}, benchmarkResource{}},
		{"equal start is ambiguous", []object{old, newer, tied}, []object{oldCopy, newCopy, child(tied, "tied-data", 68)}, benchmarkResource{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, got := latestKubescapeArchive(serving, test.parents, test.transfers, now)
			if benchmarkIdentity(got) != test.want {
				t.Fatal("the selected transfer does not match the exact archive window")
			}
		})
	}
}

func TestKubescapeRetirementAfterArchiveExpiryRequiresDurableEvidenceAndSameServingStorage(t *testing.T) {
	for _, trial := range []struct {
		name                string
		expired             bool
		outcome             string
		podReplaced         bool
		pvReplaced          bool
		wantArchiveRead     bool
		wantRetireAdmission bool
	}{
		{name: "verified scratch with active archive", outcome: "verified", wantArchiveRead: true},
		{name: "expired archive without an outcome", expired: true, wantArchiveRead: true},
		{name: "durable proof survives expiry and serving Pod replacement", expired: true, outcome: "verified", podReplaced: true,
			wantRetireAdmission: true},
		{name: "durable failure survives expiry", expired: true, outcome: "failed", wantRetireAdmission: true},
		{name: "expired archive cannot authorize cleanup after storage replacement", expired: true, outcome: "verified", pvReplaced: true},
	} {
		t.Run(trial.name, func(t *testing.T) {
			r := kubescapeReplayCompletedFixture(t)
			r.Archive.Expires = time.Now().Add(time.Hour)
			if trial.expired {
				r.Archive.Expires = time.Now().Add(-time.Hour)
			}
			if trial.outcome != "verified" {
				r.Result, r.Attachment = nil, nil
			}
			if trial.outcome == "failed" {
				r.Failure = &kubescapeReplayFailure{Phase: "FailedValidation"}
			}
			storage := r.Archive.Storage
			claim := rustFSObject("v1", "PersistentVolumeClaim", storage.Claim.Namespace, storage.Claim.Name, 290,
				object{"storageClassName": "longhorn-v2", "volumeMode": "Filesystem", "volumeName": storage.PV.Name},
				object{"phase": "Bound", "capacity": object{"storage": strconv.FormatUint(defaultFilesystemBackupBytes, 10)}})
			valueObject(claim, "metadata")["uid"] = storage.Claim.UID
			pv := rustFSObject("v1", "PersistentVolume", "", storage.PV.Name, 291, object{
				"storageClassName": "longhorn-v2", "persistentVolumeReclaimPolicy": "Retain",
				"csi":      object{"driver": "driver.longhorn.io", "volumeHandle": storage.Volume.Name},
				"claimRef": object{"name": storage.Claim.Name, "namespace": storage.Claim.Namespace, "uid": storage.Claim.UID},
			}, object{"phase": "Bound"})
			if !trial.pvReplaced {
				valueObject(pv, "metadata")["uid"] = storage.PV.UID
			}
			volume := rustFSObject("longhorn.io/v1beta2", "Volume", "longhorn-system", storage.Volume.Name, 292,
				object{"dataEngine": "v2"}, object{"state": "attached", "robustness": "healthy", "currentNodeID": "worker-a"})
			valueObject(volume, "metadata")["uid"] = storage.Volume.UID
			pod := rustFSObject("v1", "Pod", storage.Pod.Namespace, storage.Pod.Name, 293, object{
				"nodeName": "worker-a",
				"volumes":  []any{object{"name": "data", "persistentVolumeClaim": object{"claimName": storage.Claim.Name}}},
				"containers": []any{object{"name": "apiserver",
					"volumeMounts": []any{object{"name": "data", "mountPath": "/data"}},
				}},
			}, object{"phase": "Running", "conditions": []any{object{"type": "Ready", "status": "True"}}})
			if !trial.podReplaced {
				valueObject(pod, "metadata")["uid"] = storage.Pod.UID
			}
			var readBackup bool
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if len(data) != 0 || !kubescapeReplayReadAllowed(program, args...) {
					t.Fatal("retirement admission must only use the existing protected read scope")
				}
				switch args[3] {
				case "persistentvolumeclaims":
					return json.Marshal(claim)
				case "persistentvolumes":
					return json.Marshal(pv)
				case "volumes.longhorn.io":
					return json.Marshal(volume)
				case "pods":
					return json.Marshal(object{"items": []object{pod}})
				case "backupstoragelocations.velero.io":
					readBackup = true
					return nil, errors.New("archive cannot be read")
				default:
					t.Fatalf("unexpected read %v", args)
					return nil, nil
				}
			}}
			err := r.verifyKubescapeRetirementSource(t.Context(), c)
			if (err == nil) != trial.wantRetireAdmission || readBackup != trial.wantArchiveRead {
				t.Fatalf("retirement admission returned %v, archive read=%t", err, readBackup)
			}
		})
	}
}
