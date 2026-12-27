package main

import "testing"

func TestActualBudgetOffsiteObserverCommandScope(t *testing.T) {
	const pvc = "pvc-12345678-9abc-4def-8123-456789abcdef"
	for _, test := range []struct {
		name string
		args []string
		want bool
	}{
		{name: "serving claim", args: []string{"get", "persistentvolumeclaim", actualBudgetV2Claim, "--output=json", "--namespace=actual-budget"}, want: true},
		{name: "native V2 volume", args: []string{"get", "volumes.longhorn.io", pvc, "--output=json", "--namespace=longhorn-system"}, want: true},
		{name: "Velero inventory", args: []string{"get", "podvolumebackups.velero.io", "--output=json", "--namespace=velero"}, want: true},
		{name: "foreign claim", args: []string{"get", "persistentvolumeclaim", "foreign", "--output=json", "--namespace=actual-budget"}},
		{name: "all namespace pods", args: []string{"get", "pods", "--output=json", "--all-namespaces"}},
		{name: "secret requested", args: []string{"get", "secrets", "--output=json", "--namespace=actual-budget"}},
		{name: "apply", args: []string{"apply", "--filename=-", "--dry-run=server"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			args := append([]string{"--context=admin@prod", "--request-timeout=20s"}, test.args...)
			if got := actualBudgetOffsiteReadAllowed("kubectl", args...); got != test.want {
				t.Fatalf("allowed = %t, want %t", got, test.want)
			}
		})
	}
}

func TestActualBudgetOffsiteObservationRejectsAnotherScopedArchiveTransfer(t *testing.T) {
	archived, backup := actualBudgetOffsiteFixture()
	claim := benchmarkResource{Name: actualBudgetV2Claim, Namespace: actualBudgetNamespace, UID: actualBudgetReplayFixtureUID}
	parent := object{"kind": "Backup", "metadata": object{"name": backup.Parent.Name, "uid": backup.Parent.UID}}
	children := func() object {
		return object{
			"kind": "PodVolumeBackup", "metadata": object{
				"name": backup.Transfer.Name, "namespace": "velero", "uid": backup.Transfer.UID,
				"labels":      object{"velero.io/backup-name": backup.Parent.Name, "velero.io/backup-uid": backup.Parent.UID, "velero.io/pvc-uid": claim.UID},
				"annotations": object{"velero.io/pvc-name": claim.Name},
				"ownerReferences": []any{object{
					"apiVersion": "velero.io/v1", "kind": "Backup", "name": backup.Parent.Name, "uid": backup.Parent.UID, "controller": true,
				}},
			},
			"spec": object{
				"pod":    object{"name": archived.Pod.Name, "namespace": archived.Pod.Namespace, "uid": archived.Pod.UID, "kind": "Pod"},
				"volume": "data", "backupStorageLocation": "default", "uploaderType": "kopia",
			},
			"status": object{
				"phase": "Completed", "completionTimestamp": "2026-12-13T02:18:42Z", "snapshotID": backup.Snapshot,
				"progress": object{"bytesDone": float64(backup.Bytes), "totalBytes": float64(backup.Bytes)},
			},
		}
	}
	selected := children()
	if !actualBudgetUniqueArchiveTransfer([]object{selected}, parent, claim, archived, backup) {
		t.Fatal("the sole exact archived transfer was rejected")
	}
	other := children()
	valueObject(other, "metadata")["name"] = "other-transfer"
	valueObject(other, "metadata")["uid"] = "ffffffff-ffff-4fff-8fff-ffffffffffff"
	valueObject(other, "metadata", "labels")["velero.io/pvc-uid"] = "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee"
	valueObject(other, "spec", "pod")["name"] = archived.ReplicaSet.Name + "-abcde"
	valueObject(other, "spec", "pod")["uid"] = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	if actualBudgetUniqueArchiveTransfer([]object{selected, other}, parent, claim, archived, backup) {
		t.Fatal("a second transfer targeting the same archived Pod selector was accepted")
	}
	valueObject(other, "spec", "pod")["name"] = "other-replicaset-abcde"
	if !actualBudgetUniqueArchiveTransfer([]object{selected, other}, parent, claim, archived, backup) {
		t.Fatal("an unrelated workload's backup transfer affected this archive")
	}
}
