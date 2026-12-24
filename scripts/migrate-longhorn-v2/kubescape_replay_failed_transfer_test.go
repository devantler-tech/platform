package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
)

func TestKubescapeReplayChecksNativeTerminalFailureWithoutWriting(t *testing.T) {
	for _, trial := range []struct {
		name        string
		restore     string
		transfer    string
		change      func(object)
		noChild     bool
		duplicate   bool
		noOwnership bool
		want        bool
	}{
		{name: "failed exact child", restore: "Failed", transfer: "Failed", want: true},
		{name: "canceled exact child", restore: "PartiallyFailed", transfer: "Canceled", want: true},
		{name: "completed child under failed restore", restore: "PartiallyFailed", transfer: "Completed", want: true},
		{name: "failed before starting", restore: "FailedValidation", noChild: true, want: true},
		{name: "active child", restore: "Failed", transfer: "InProgress"},
		{name: "child still canceling", restore: "Failed", transfer: "Canceling"},
		{name: "unexpected child before validation", restore: "FailedValidation", transfer: "Failed"},
		{name: "duplicate exact children", restore: "Failed", transfer: "Failed", duplicate: true},
		{name: "related child with foreign owner", restore: "Failed", transfer: "Failed", noOwnership: true},
		{name: "foreign snapshot", restore: "Failed", transfer: "Failed", change: func(child object) {
			valueObject(child, "spec")["snapshotID"] = "foreign"
		}},
		{name: "exposure active", restore: "Failed", transfer: "Canceled", change: func(child object) {
			valueObject(child, "metadata", "labels")["velero.io/expose-on-going"] = "true"
		}},
		{name: "preparation timeout precedes transfer", restore: "Failed", transfer: "Failed", want: true, change: func(child object) {
			status := valueObject(child, "status")
			delete(status, "completionTimestamp")
			status["message"] = "timeout on preparing PVR"
		}},
		{name: "missing generic completion", restore: "Failed", transfer: "Failed", change: func(child object) {
			delete(valueObject(child, "status"), "completionTimestamp")
		}},
	} {
		t.Run(trial.name, func(t *testing.T) {
			r := kubescapeReplayCompletedFixture(t)
			r.Result = nil
			assets, err := r.replayAssets()
			if err != nil {
				t.Fatal(err)
			}
			restore := cloneKubescapeReplayFixture(assets.Restore.restore)
			restoreID := r.asset("restore")
			meta := valueObject(restore, "metadata")
			meta["uid"], meta["resourceVersion"] = restoreID.UID, "271"
			const finished = "2026-12-15T14:00:00Z"
			restore["status"] = object{"phase": trial.restore, "completionTimestamp": finished}
			if trial.restore != "FailedValidation" {
				spec := valueObject(restore, "spec")
				if schedule := r.Archive.Source.BackupSchedule; schedule != "" {
					spec["scheduleName"] = schedule
				}
				spec["excludedResources"] = append(slices.Clone(spec["excludedResources"].([]any)), "nodes", "events", "events.events.k8s.io",
					"backups.velero.io", "restores.velero.io", "resticrepositories.velero.io", "csinodes.storage.k8s.io",
					"volumeattachments.storage.k8s.io", "backuprepositories.velero.io")
			}
			transfers := []object{rustFSObject("velero.io/v1", "PodVolumeRestore", "velero", "unrelated", 273, nil, nil)}
			if !trial.noChild {
				pod, claim := r.Attachment.Pod, r.asset("claim")
				payload := kubescapeRestorePayload(r.Archive.Source, assets)
				child := rustFSObject("velero.io/v1", "PodVolumeRestore", "velero", "replay-child", 271,
					object{"pod": object{"kind": "Pod", "name": pod.Name, "namespace": pod.Namespace, "uid": pod.UID},
						"sourceNamespace": payload.Namespace, "volume": payload.Volume, "backupStorageLocation": payload.Location,
						"snapshotID": payload.Snapshot, "snapshotSize": float64(payload.Bytes), "uploaderType": "kopia"},
					object{"phase": trial.transfer, "completionTimestamp": finished})
				meta := valueObject(child, "metadata")
				meta["labels"] = object{"velero.io/restore-name": restoreID.Name, "velero.io/restore-uid": restoreID.UID,
					"velero.io/pod-uid": pod.UID, "velero.io/pvc-uid": claim.UID}
				if !trial.noOwnership {
					meta["ownerReferences"] = []any{
						object{"apiVersion": "velero.io/v1", "kind": "Restore", "name": restoreID.Name, "uid": restoreID.UID, "controller": true},
					}
				}
				if trial.change != nil {
					trial.change(child)
				}
				transfers = append(transfers, child)
				if trial.duplicate {
					other := cloneKubescapeReplayFixture(child)
					valueObject(other, "metadata")["name"] = "another-child"
					valueObject(other, "metadata")["uid"] = rustFSFixtureUID(272)
					transfers = append(transfers, other)
				}
			}
			r.Attachment = nil
			var listed bool
			c := client{context: "admin@prod", run: func(_ context.Context, input []byte, program string, args ...string) ([]byte, error) {
				if len(input) != 0 || program != "kubectl" || len(args) < 4 || args[2] != "get" {
					t.Fatal("terminal observation must use read-only native requests")
				}
				switch args[3] {
				case "restores.velero.io":
					return json.Marshal(restore)
				case "podvolumerestores.velero.io":
					listed = true
					return json.Marshal(object{"items": transfers})
				default:
					t.Fatalf("unexpected resource %q", args[3])
					return nil, nil
				}
			}}
			j := kubescapeReplayJournal{Record: r}
			got, err := j.readRestoreResult(t.Context(), c, assets)
			if !listed || got != (benchmarkResource{}) || !errors.Is(err, errReadinessTerminal) ||
				errors.Is(err, errKubescapeReplayFailedTransferTerminal) != trial.want {
				t.Fatalf("result=%+v listed=%t err=%v want terminal failure evidence=%t", got, listed, err, trial.want)
			}
		})
	}
}
