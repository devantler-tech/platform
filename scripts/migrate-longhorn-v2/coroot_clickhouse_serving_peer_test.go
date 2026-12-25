package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestClickHouseServingPeerVerifiesAllReplicatedTablesDuringOneMemberStop(t *testing.T) {
	const member = "coroot-clickhouse-shard-0-1"
	tables := []corootClickHouseTable{
		{Database: "fixture", Name: "events", Engine: "ReplicatedMergeTree"},
		{Database: "fixture", Name: "local", Engine: "MergeTree"},
	}
	healthy := corootClickHouseReplica{
		Database: "fixture", Name: "events", Engine: "ReplicatedMergeTree", Replica: member, KeeperPath: "/fixture/events",
		ReadOnly: "0", SessionExpired: "0", PartsToCheck: "0", DelaySeconds: "0", LostParts: "0",
		ActiveReplicas: 1, TotalReplicas: 2, QueueErrorAbsent: 1, KeeperErrorAbsent: 1,
	}
	if err := verifyCorootClickHousePeerReplicasWritable(member, tables, []corootClickHouseReplica{healthy}); err != nil {
		t.Fatalf("the independently verified member must be allowed to serve while its peer is stopped: %v", err)
	}
	readOnly := healthy
	readOnly.ReadOnly = "1"
	foreign := healthy
	foreign.Replica = "coroot-clickhouse-shard-0-0"
	for _, trial := range []struct {
		replicas []corootClickHouseReplica
		reason   string
	}{
		{[]corootClickHouseReplica{readOnly}, "read-only or lacks a healthy Keeper session"},
		{[]corootClickHouseReplica{foreign}, "unexpected table or Keeper identity"},
		{[]corootClickHouseReplica{healthy, healthy}, "unexpected table or Keeper identity"},
	} {
		if err := verifyCorootClickHousePeerReplicasWritable(member, tables, trial.replicas); err == nil || !strings.Contains(err.Error(), trial.reason) {
			t.Fatalf("the serving peer check did not report %q: %v", trial.reason, err)
		}
	}
	tables = append(tables, corootClickHouseTable{Database: "fixture", Name: "metrics", Engine: "ReplicatedMergeTree"})
	if err := verifyCorootClickHousePeerReplicasWritable(member, tables, []corootClickHouseReplica{healthy}); err == nil ||
		!strings.Contains(err.Error(), "replicated tables lack current proof") {
		t.Fatalf("every replicated table must have current serving proof: %v", err)
	}
}

func TestClickHouseRecoveryRequiresStablePeerReadbackAcrossSQL(t *testing.T) {
	oldPoll := readinessPoll
	readinessPoll = time.Millisecond
	t.Cleanup(func() { readinessPoll = oldPoll })
	record := clickHouseCutoverFixture(t)
	record.AttemptRun = "12345678903"
	cohort := record.Stage.Before
	member := cohort.Members[1]
	const restarted = "2026-12-03T02:00:00Z"
	for _, trial := range []struct {
		name               string
		restartAcrossSQL   bool
		changeProvider     bool
		selectedStopped    bool
		quietKeeperError   bool
		activeIdentity     string
		expectVerifiedPeer bool
		queueCase          string
		wantQueueReads     int
	}{
		{name: "same storage recovered", expectVerifiedPeer: true},
		{name: "restart during SQL", restartAcrossSQL: true},
		{name: "different provider disk", changeProvider: true},
		{name: "quiet Keeper reads while selected member is stopped", selectedStopped: true, quietKeeperError: true, expectVerifiedPeer: true},
		{name: "single active identity before stopping is refused", quietKeeperError: true},
		{name: "single active identity must be the serving peer", selectedStopped: true, quietKeeperError: true, activeIdentity: cohort.Members[0].Pod.Name},
		{name: "young queued fetch drains before admitting the peer", queueCase: "young fetch", wantQueueReads: 2, expectVerifiedPeer: true},
		{name: "fetch failure never admits the peer", queueCase: "failed fetch", wantQueueReads: 1},
		{name: "postponed storage merge never admits the peer", queueCase: "postponed merge", wantQueueReads: 1},
		{name: "empty task view cannot override still-queued replica state", queueCase: "no tasks", wantQueueReads: 1},
		{name: "peer restart during fetch wait is refused", queueCase: "young fetch", wantQueueReads: 2, restartAcrossSQL: true},
	} {
		t.Run(trial.name, func(t *testing.T) {
			record := record
			if trial.selectedStopped {
				record.Phase, record.StopRequestedAt = "clean-shutdown", "2026-12-03T01:02:03Z"
				record.PodFence = benchmarkFenceReceipt{
					PolicyUID: "ff40aa18-908a-48a6-ba06-25116e432071", BindingUID: "d531657a-75ff-45a9-8431-6f99981e21c5",
				}
				record.ClaimFence = benchmarkFenceReceipt{
					PolicyUID: "8a33adfc-417b-4569-8faa-172d4f7bdce9", BindingUID: "71fa5c79-ade2-42d7-bea2-523bb2d754fb",
				}
			}
			objects := clickHouseServingPeerObjects(cohort, member, restarted)
			if trial.changeProvider {
				valueObject(objects["persistentvolume"], "spec", "csi")["volumeHandle"] = "987"
			}
			podReads, sqlReads, queueReads := 0, 0, 0
			c := client{context: "admin@prod", run: func(_ context.Context, input []byte, program string, args ...string) ([]byte, error) {
				if input != nil || program != "kubectl" || len(args) < 4 {
					t.Fatalf("unexpected recovery operation: %s %v", program, args)
				}
				if args[2] == "exec" {
					sqlReads++
					switch args[len(args)-1] {
					case corootClickHouseTablesQuery:
						return append(mustClickHouseJSON(t, corootClickHouseTable{Database: "fixture", Name: "events", Engine: "ReplicatedMergeTree"}), '\n'), nil
					case corootClickHouseReplicasQuery:
						row := corootClickHouseReplica{
							Database: "fixture", Name: "events", Engine: "ReplicatedMergeTree", Replica: member.Pod.Name,
							KeeperPath: "/fixture/events", ReadOnly: "0", SessionExpired: "0", PartsToCheck: "0", DelaySeconds: "0",
							LostParts: "0", ActiveReplicas: 1, TotalReplicas: 2, QueueErrorAbsent: 1, KeeperErrorAbsent: 1,
						}
						if trial.quietKeeperError {
							row.QueueErrorAbsent, row.QueueErrorCode = 0, 999
							row.QueueDepth, row.FutureParts = "0", "0"
							row.ActiveReplicaNames = []string{member.Pod.Name}
							if trial.activeIdentity != "" {
								row.ActiveReplicaNames[0] = trial.activeIdentity
							}
							row.LogMaximum, row.LogPointer = 51, 52
							row.LastQueueUpdateUnix, row.KeeperReadAtUnix = 96, 100+uint64(sqlReads)
						}
						if trial.queueCase != "" {
							row.QueueErrorAbsent, row.QueueErrorCode = 0, 999
							row.ActiveReplicas, row.ActiveReplicaNames = 2, []string{cohort.Members[0].Pod.Name, cohort.Members[1].Pod.Name}
							row.LogMaximum, row.LogPointer = 51, 52
							row.LastQueueUpdateUnix, row.KeeperReadAtUnix = 101, 110+uint64(sqlReads)
							row.QueueDepth, row.FutureParts = "0", "0"
							if queueReads < 2 {
								row.QueueDepth = "1"
							}
						}
						return append(mustClickHouseJSON(t, row), '\n'), nil
					case corootClickHouseKeeperErrorQuery:
						if !trial.quietKeeperError && trial.queueCase == "" {
							t.Fatal("an error-free queue needs no error ledger")
						}
						if trial.queueCase != "" {
							return mustClickHouseJSON(t, corootClickHouseKeeperError{LastErrorUnix: 100, ReadAtUnix: 110 + uint64(sqlReads)}), nil
						}
						return mustClickHouseJSON(t, corootClickHouseKeeperError{LastErrorUnix: 100, ReadAtUnix: 100 + uint64(sqlReads)}), nil
					case corootClickHouseQueueQuery:
						queueReads++
						switch trial.queueCase {
						case "young fetch":
							if queueReads == 1 {
								return []byte(`{"Kind":"GET_PART","Pending":"1","Executing":"1","Failed":"0","Tries":1,"Postponed":0,"OldestUnix":112,"ObservedUnix":113,"ErrorCodes":[0],"PostponeReasons":["NONE"]}`), nil
							}
						case "failed fetch":
							return []byte(`{"Kind":"GET_PART","Pending":"1","Executing":"0","Failed":"1","Tries":2,"Postponed":0,"OldestUnix":112,"ObservedUnix":113,"ErrorCodes":[210],"PostponeReasons":["NONE"]}`), nil
						case "postponed merge":
							return []byte(`{"Kind":"MERGE_PARTS","Pending":"1","Executing":"0","Failed":"0","Tries":0,"Postponed":9,"OldestUnix":90,"ObservedUnix":113,"ErrorCodes":[0],"PostponeReasons":["PART_SIZE_LIMIT"]}`), nil
						case "no tasks":
						default:
							t.Fatal("the certified peer needed no extra queue reads")
						}
						return nil, nil
					}
					t.Fatalf("unexpected query during recovery: %s", args[len(args)-1])
				}
				if args[2] != "get" || objects[args[3]] == nil {
					t.Fatalf("unexpected recovery read: %s %v", program, args)
				}
				if args[3] == "pod" {
					if args[4] == cohort.Members[record.Stage.Ordinal].Pod.Name && trial.selectedStopped {
						return nil, nil
					}
					podReads++
					statuses, _ := value(objects["pod"], "status", "containerStatuses").([]any)
					status, _ := statuses[0].(object)
					if podReads == 2 && trial.restartAcrossSQL {
						valueObject(status, "state")["running"] = object{"startedAt": "2026-12-03T02:01:00Z"}
					}
				}
				return json.Marshal(objects[args[3]])
			}}
			journal := corootClickHouseCutoverJournal{client: c, record: record}
			peer, err := journal.readVerifiedServingPeer(t.Context(), true)
			if queueReads != trial.wantQueueReads {
				t.Fatalf("read the task queue %d times, want %d: %v", queueReads, trial.wantQueueReads, err)
			}
			if trial.expectVerifiedPeer {
				wantSQL := 2
				if trial.quietKeeperError {
					wantSQL = 5
				}
				if trial.queueCase != "" {
					wantSQL = 13
				}
				if err != nil || peer.Process.StartedAt != restarted || podReads != 2 || sqlReads != wantSQL {
					t.Fatalf("expected a restarted peer verified around both SQL reads: %v", err)
				}
			} else if err == nil {
				t.Fatal("an unstable or changed provider admission was accepted")
			}
		})
	}
}

func clickHouseServingPeerObjects(cohort corootClickHouseSourceSet, member corootClickHouseSource, started string) map[string]object {
	metadata := func(name, namespace, uid string) object {
		return object{"name": name, "namespace": namespace, "uid": uid, "resourceVersion": "19"}
	}
	claim, pv := member.Volume.Claim, member.Volume.PV
	controllerMeta := metadata(cohort.Controller.Name, cohort.Controller.Namespace, cohort.Controller.UID)
	controllerMeta["generation"] = cohort.Generation
	podMeta := metadata(member.Pod.Name, member.Pod.Namespace, member.Pod.UID)
	podMeta["labels"] = object{"controller-revision-hash": cohort.Revision}
	podMeta["ownerReferences"] = []any{object{
		"apiVersion": "apps/v1", "kind": "StatefulSet", "name": cohort.Controller.Name, "uid": cohort.Controller.UID, "controller": true,
	}}
	attachment := object{
		"apiVersion": "storage.k8s.io/v1", "kind": "VolumeAttachment",
		"metadata": metadata("csi-attachment", "", "88888888-8888-4888-8888-888888888888"),
		"spec":     object{"source": object{"persistentVolumeName": pv}, "attacher": hetznerCSIDriver, "nodeName": member.Node},
		"status":   object{"attached": true},
	}
	return map[string]object{
		"statefulset": {"apiVersion": "apps/v1", "kind": "StatefulSet", "metadata": controllerMeta,
			"status": object{"currentRevision": cohort.Revision, "updateRevision": cohort.Revision}},
		"volumeattachments.storage.k8s.io": {"apiVersion": "v1", "kind": "List", "items": []any{attachment}},
		"pod": {"apiVersion": "v1", "kind": "Pod", "metadata": podMeta,
			"spec": object{"nodeName": member.Node, "volumes": []any{object{"name": "data", "persistentVolumeClaim": object{"claimName": claim}}},
				"containers": []any{object{"name": corootClickHouseContainer, "volumeMounts": []any{object{"name": "data", "mountPath": "/var/lib/clickhouse"}}}}},
			"status": object{"phase": "Running", "conditions": []any{object{"type": "Ready", "status": "True"}},
				"containerStatuses": []any{object{"name": corootClickHouseContainer, "ready": true, "imageID": corootClickHouseImage,
					"containerID": "containerd://" + strings.Repeat("4", 64), "restartCount": 1,
					"state": object{"running": object{"startedAt": started}}}}}},
		"persistentvolumeclaim": {"apiVersion": "v1", "kind": "PersistentVolumeClaim",
			"metadata": metadata(claim, member.Pod.Namespace, member.Volume.ClaimUID),
			"spec": object{"volumeName": pv, "storageClassName": "hcloud", "volumeMode": "Filesystem", "accessModes": []any{"ReadWriteOnce"},
				"resources": object{"requests": object{"storage": "35Gi"}}},
			"status": object{"phase": "Bound", "capacity": object{"storage": "35Gi"}}},
		"persistentvolume": {"apiVersion": "v1", "kind": "PersistentVolume", "metadata": metadata(pv, "", member.Volume.PVUID),
			"spec": object{"storageClassName": "hcloud", "volumeMode": "Filesystem", "accessModes": []any{"ReadWriteOnce"},
				"persistentVolumeReclaimPolicy": "Retain", "capacity": object{"storage": "35Gi"},
				"csi":      object{"driver": hetznerCSIDriver, "volumeHandle": member.Volume.Handle},
				"claimRef": object{"namespace": member.Pod.Namespace, "name": claim, "uid": member.Volume.ClaimUID}},
			"status": object{"phase": "Bound"}},
	}
}

func mustClickHouseJSON(t *testing.T, data any) []byte {
	t.Helper()
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
