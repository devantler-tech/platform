package main

import "testing"

func TestOpenBaoAuditRestoreRequiresTheOnlyExactAuditTransfer(t *testing.T) {
	const restoreUID = "5c71ff5a-446e-4e31-804e-6cc92f9cc7ac"
	const podUID = "5f906c53-29b6-46ce-be09-13f92d2e6856"
	const pvcUID = "3730ec00-5b2b-4ab4-91ca-065c530a4f6c"
	const snapshot = "42d4ea7843943431a2924d7f0a229615"
	const namespace = "openbao-audit-restore-12345678901"
	for _, variant := range []string{"exact", "other data source", "other restored claim", "other snapshot", "partial bytes", "second restore transfer"} {
		t.Run(variant, func(t *testing.T) {
			parent := object{"apiVersion": "velero.io/v1", "kind": "Restore", "metadata": object{
				"name": namespace, "namespace": "velero", "uid": restoreUID, "resourceVersion": "17"}}
			pod := benchmarkResource{Name: "openbao-2", Namespace: namespace, UID: podUID}
			claim := benchmarkResource{Name: openBaoAuditRestoreClaim, Namespace: namespace, UID: pvcUID}
			source := openBaoAuditSnapshot{Pod: benchmarkResource{Name: "openbao-2", Namespace: "openbao"}, Snapshot: snapshot, Bytes: 22 * recoveryGiB}
			labels := object{"velero.io/restore-name": namespace, "velero.io/restore-uid": restoreUID, "velero.io/pod-uid": podUID, "velero.io/pvc-uid": pvcUID}
			spec := object{"pod": object{"kind": "Pod", "namespace": namespace, "name": pod.Name, "uid": podUID},
				"sourceNamespace": "openbao", "volume": "audit", "backupStorageLocation": "default", "uploaderType": "kopia",
				"snapshotID": snapshot, "snapshotSize": float64(source.Bytes)}
			progress := object{"totalBytes": float64(source.Bytes), "bytesDone": float64(source.Bytes)}
			transfer := object{"apiVersion": "velero.io/v1", "kind": "PodVolumeRestore", "metadata": object{
				"name": "audit-transfer", "namespace": "velero", "uid": "fae0f9f9-eb70-4352-9327-ec085e945aed", "resourceVersion": "21",
				"labels": labels, "ownerReferences": []any{object{"apiVersion": "velero.io/v1", "kind": "Restore", "controller": true, "uid": restoreUID, "name": namespace}}},
				"spec": spec, "status": object{"phase": "Completed", "completionTimestamp": "2026-12-05T20:04:47Z", "progress": progress}}
			transfers := []object{transfer}
			switch variant {
			case "other data source":
				spec["volume"] = "data"
			case "other restored claim":
				labels["velero.io/pvc-uid"] = restoreUID
			case "other snapshot":
				spec["snapshotID"] = "45b330a1baeb7a555e6ca0d5f4663ee0"
			case "partial bytes":
				progress["bytesDone"] = float64(source.Bytes - 1)
			case "second restore transfer":
				transfers = append(transfers, object{"metadata": object{"labels": object{"velero.io/restore-name": namespace}}})
			}
			got := verifyOpenBaoAuditRestoreTransfer(parent, pod, claim, source, transfers)
			if (got == nil) != (variant == "exact") {
				t.Fatalf("unexpected transfer verdict: %v", got)
			}
		})
	}
}
