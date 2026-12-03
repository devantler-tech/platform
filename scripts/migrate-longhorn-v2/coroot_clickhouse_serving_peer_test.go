package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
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
	if !corootClickHousePeerReplicasWritable(member, tables, []corootClickHouseReplica{healthy}) {
		t.Fatal("the independently verified member must be allowed to serve while its peer is stopped")
	}
	readOnly := healthy
	readOnly.ReadOnly = "1"
	foreign := healthy
	foreign.Replica = "coroot-clickhouse-shard-0-0"
	for _, replicas := range [][]corootClickHouseReplica{{readOnly}, {foreign}, {healthy, healthy}} {
		if corootClickHousePeerReplicasWritable(member, tables, replicas) {
			t.Fatal("a read-only, foreign or duplicated replica cannot prove the surviving member's service")
		}
	}
	tables = append(tables, corootClickHouseTable{Database: "fixture", Name: "metrics", Engine: "ReplicatedMergeTree"})
	if corootClickHousePeerReplicasWritable(member, tables, []corootClickHouseReplica{healthy}) {
		t.Fatal("every replicated table must have current serving proof")
	}
}

func TestClickHouseRecoveryRequiresStablePeerReadbackAcrossSQL(t *testing.T) {
	record := clickHouseCutoverFixture(t)
	record.AttemptRun = "12345678903"
	cohort := record.Stage.Before
	member := cohort.Members[1]
	const restarted = "2026-12-03T02:00:00Z"
	for _, trial := range []struct {
		name               string
		restartAcrossSQL   bool
		changeProvider     bool
		expectVerifiedPeer bool
	}{
		{name: "same storage recovered", expectVerifiedPeer: true},
		{name: "restart during SQL", restartAcrossSQL: true},
		{name: "different provider disk", changeProvider: true},
	} {
		t.Run(trial.name, func(t *testing.T) {
			objects := clickHouseServingPeerObjects(cohort, member, restarted)
			if trial.changeProvider {
				valueObject(objects["persistentvolume"], "spec", "csi")["volumeHandle"] = "987"
			}
			podReads, sqlReads := 0, 0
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
						return append(mustClickHouseJSON(t, corootClickHouseReplica{
							Database: "fixture", Name: "events", Engine: "ReplicatedMergeTree", Replica: member.Pod.Name,
							KeeperPath: "/fixture/events", ReadOnly: "0", SessionExpired: "0", PartsToCheck: "0", DelaySeconds: "0",
							LostParts: "0", ActiveReplicas: 1, TotalReplicas: 2, QueueErrorAbsent: 1, KeeperErrorAbsent: 1,
						}), '\n'), nil
					}
					t.Fatalf("unexpected query during recovery: %s", args[len(args)-1])
				}
				if args[2] != "get" || objects[args[3]] == nil {
					t.Fatalf("unexpected recovery read: %s %v", program, args)
				}
				if args[3] == "pod" {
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
			if trial.expectVerifiedPeer {
				if err != nil || peer.Process.StartedAt != restarted || podReads != 2 || sqlReads != 2 {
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
