package main

import (
	"testing"
	"time"
)

func TestOpenBaoAuditArchiveBindsTheExactCompletedTransfer(t *testing.T) {
	const namespace = "openbao"
	const claimName = "audit-openbao-0"
	const claimUID = "81d1666e-4d86-4f66-8632-9d6fdb0e3c04"
	const parentUID = "bfa06695-d642-4a2d-b0ef-5aa44b456a87"
	const parentName = "velero-daily-full-20261205021700"
	const podUID = "170b026b-95bb-40e6-a753-285514b24f07"
	const snapshot = "d27ab5d36e174b28b03e1ab0d383cb41"
	now := time.Date(2026, 12, 5, 15, 0, 0, 0, time.UTC)
	for _, scenario := range []struct {
		name string
		want bool
	}{
		{"completed parent", true}, {"partial parent remains a replay candidate", true}, {"expired", false},
		{"different claim UID", false}, {"different source namespace", false}, {"Raft data volume", false},
		{"wrong parent UID", false}, {"untrusted storage location", false}, {"missing completion", false},
		{"incomplete payload", false}, {"no snapshot", false}, {"ambiguous repeated transfer", false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			claim := benchmarkResource{Namespace: namespace, Name: claimName, UID: claimUID}
			parent := object{"apiVersion": "velero.io/v1", "kind": "Backup",
				"metadata": object{"name": parentName, "namespace": "velero", "uid": parentUID, "resourceVersion": "135"},
				"spec":     object{"storageLocation": "default"},
				"status": object{"phase": "Completed", "startTimestamp": "2026-12-05T02:17:00Z",
					"completionTimestamp": "2026-12-05T04:23:00Z", "expiration": "2026-12-19T02:17:00Z"}}
			owner := object{"apiVersion": "velero.io/v1", "kind": "Backup", "name": parentName, "uid": parentUID, "controller": true}
			labels := object{"velero.io/pvc-uid": claimUID, "velero.io/backup-name": parentName, "velero.io/backup-uid": parentUID}
			pod := object{"kind": "Pod", "namespace": namespace, "name": "openbao-0", "uid": podUID}
			tags := object{"backup": parentName, "backup-uid": parentUID, "ns": namespace, "pod": "openbao-0", "pod-uid": podUID, "pvc-uid": claimUID, "volume": "audit"}
			spec := object{"pod": pod, "tags": tags, "volume": "audit", "uploaderType": "kopia", "backupStorageLocation": "default"}
			progress := object{"totalBytes": float64(22 * recoveryGiB), "bytesDone": float64(22 * recoveryGiB)}
			status := object{"phase": "Completed", "completionTimestamp": "2026-12-05T03:48:00Z", "snapshotID": snapshot, "progress": progress}
			transfer := object{"apiVersion": "velero.io/v1", "kind": "PodVolumeBackup", "metadata": object{
				"name": "audit-transfer", "namespace": "velero", "uid": "e9193da4-68d9-4c54-ba62-e2a54e5fe5f4",
				"resourceVersion": "138", "labels": labels, "ownerReferences": []any{owner}}, "spec": spec, "status": status}
			transfers := []object{transfer}
			switch scenario.name {
			case "partial parent remains a replay candidate":
				valueObject(parent, "status")["phase"] = "PartiallyFailed"
			case "expired":
				valueObject(parent, "status")["expiration"] = "2026-12-05T14:00:00Z"
			case "different claim UID":
				labels["velero.io/pvc-uid"] = podUID
			case "different source namespace":
				pod["namespace"] = "observability"
			case "Raft data volume":
				spec["volume"] = "data"
			case "wrong parent UID":
				owner["uid"] = podUID
			case "untrusted storage location":
				spec["backupStorageLocation"] = "other"
			case "missing completion":
				delete(status, "completionTimestamp")
			case "incomplete payload":
				progress["bytesDone"] = float64(1)
			case "no snapshot":
				delete(status, "snapshotID")
			case "ambiguous repeated transfer":
				transfers = append(transfers, transfer)
			}
			got, err := selectOpenBaoAuditSnapshot(claim, "openbao-0", parent, transfers, now)
			if (err == nil) != scenario.want || scenario.want && (got.Snapshot != snapshot || got.Bytes != 22*recoveryGiB || got.ParentPhase != text(parent, "status", "phase")) {
				t.Fatalf("unexpected historical audit backup binding: %v", err)
			}
		})
	}
}

func TestOpenBaoAuditArchiveRequiresItsOwnFirstMainConfirmation(t *testing.T) {
	for _, tt := range []struct {
		name, key, value string
		want             bool
	}{
		{name: "first protected read", want: true},
		{name: "branch", key: "GITHUB_REF", value: "refs/heads/feature"},
		{name: "retry", key: "GITHUB_RUN_ATTEMPT", value: "2"},
		{name: "different confirmation", key: "LONGHORN_V2_CONFIRM", value: "retire-openbao-stage"},
		{name: "unexpected target", key: "LONGHORN_V2_NODE", value: "prod-worker-1"},
		{name: "unexpected database", key: "LONGHORN_V2_DATABASE", value: "wedding-db"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const source = "b0d69a4144f0d3301f555f433f05af7e2c59766c"
			env := map[string]string{
				"LONGHORN_V2_OPERATION": observeOpenBaoAuditArchiveOperation, "LONGHORN_V2_CONFIRM": observeOpenBaoAuditArchiveOperation,
				"GITHUB_ACTIONS": "true", "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REPOSITORY": "devantler-tech/platform",
				"GITHUB_REF": "refs/heads/main", "GITHUB_RUN_ATTEMPT": "1", "RUNNER_ENVIRONMENT": "github-hosted",
				"GITHUB_WORKFLOW_REF": "devantler-tech/platform/.github/workflows/prepare-longhorn-v2-node.yaml@refs/heads/main",
				"GITHUB_SHA":          source, "GITHUB_RUN_ID": "12345678901",
			}
			if tt.key != "" {
				env[tt.key] = tt.value
			}
			if err := authorizeOpenBaoAuditArchiveObservation(func(key string) string { return env[key] }); (err == nil) != tt.want {
				t.Fatalf("unexpected audit archive authorization: %v", err)
			}
		})
	}
}
