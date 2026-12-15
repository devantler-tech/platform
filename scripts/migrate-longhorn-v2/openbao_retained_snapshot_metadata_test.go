package main

import (
	"strings"
	"testing"
)

func TestRetainedOpenBaoSnapshotRequiresExactDetachedProviderVolume(t *testing.T) {
	binding := absentProviderMetadataBinding{
		Claim:  benchmarkResource{Namespace: "openbao", Name: "vault-snapshots-recovery"},
		PV:     benchmarkResource{Name: "pvc-original"},
		Handle: "12345",
	}
	for _, trial := range []string{"detached retained disk", "missing assignee", "other disk", "currently attached", "deprecated server differs", "owner differs", "wrong size"} {
		t.Run(trial, func(t *testing.T) {
			volume := object{
				"id": float64(12345), "status": "available", "size": float64(10),
				"assignee": nil, "server": nil, "linux_device": "/dev/disk/by-id/scsi-0HC_Volume_12345",
				"labels": object{"managed-by": "csi-driver", "pv-name": "pvc-original", "pvc-name": "vault-snapshots-recovery", "pvc-namespace": "openbao"},
			}
			switch trial {
			case "missing assignee":
				delete(volume, "assignee")
			case "other disk":
				volume["id"] = float64(12346)
			case "currently attached":
				volume["assignee"] = object{"type": "server", "id": float64(2)}
			case "deprecated server differs":
				volume["server"] = float64(2)
			case "owner differs":
				valueObject(volume, "labels")["pvc-name"] = "vault-snapshots-recovery-v2"
			case "wrong size":
				volume["size"] = float64(20)
			}
			if accepted := retainedOpenBaoSnapshotBackend(volume, binding, 10<<30); accepted != (trial == "detached retained disk") {
				t.Fatalf("unexpected retained-volume verdict: %v", accepted)
			}
		})
	}
}

func TestRetainedOpenBaoSnapshotRequiresOneActualRecoveryVerdict(t *testing.T) {
	const marker = "OPENBAO_BACKUP_RESTORE=PASS records=3 version=2.7.3"
	const timestamp = "2026-12-06T19:40:08.1964536Z "
	for _, trial := range []struct {
		name, log string
		want      bool
	}{
		{"protected restore result", "setup message\n" + timestamp + marker + "\n", true},
		{"runner echoed a script", timestamp + "echo " + marker + "\n", false},
		{"missing authentication timestamp", marker + "\n", false},
		{"duplicate verdict", strings.Repeat(timestamp+marker+"\n", 2), false},
		{"a different restore result", timestamp + "OPENBAO_BACKUP_RESTORE=PASS records=2 version=2.7.3\n", false},
	} {
		t.Run(trial.name, func(t *testing.T) {
			if accepted := checkRetainedOpenBaoRecoveryLog([]byte(trial.log), nil) == nil; accepted != trial.want {
				t.Fatalf("unexpected protected restore verdict: %v", accepted)
			}
		})
	}
}

func TestRetainedOpenBaoHistoryAllowsOnlyTheWriterCronJobsTerminalFailures(t *testing.T) {
	cron := object{"metadata": snapshotFluxTestMetadata("openbao", "vault-snapshot")}
	for _, trial := range []struct {
		name   string
		change func(job object)
		want   bool
	}{
		{name: "terminal failure from the verified writer", want: true},
		{name: "failure anticipated only", change: func(job object) {
			valueObject(job, "status")["conditions"] = []any{snapshotFluxTestCondition("FailureTarget")}
		}},
		{name: "active pod", change: func(job object) {
			valueObject(job, "status")["active"] = float64(1)
		}},
		{name: "terminating pod", change: func(job object) {
			valueObject(job, "status")["terminating"] = float64(1)
		}},
		{name: "other controller", change: func(job object) {
			valueObject(job, "spec")["managedBy"] = "example.invalid/job-controller"
		}},
		{name: "owner replaced", change: func(job object) {
			owners := value(job, "metadata", "ownerReferences").([]any)
			owners[0].(object)["uid"] = "ef7b440e-6cc2-4c7f-83b8-bae31c8e1071"
		}},
		{name: "other volume", change: func(job object) {
			valueObject(job, "spec", "template", "spec")["volumes"] = []any{
				object{"persistentVolumeClaim": object{"claimName": "vault-snapshots-recovery-v2"}},
			}
		}},
	} {
		t.Run(trial.name, func(t *testing.T) {
			job := object{
				"apiVersion": "batch/v1", "kind": "Job",
				"metadata": snapshotFluxTestMetadata("openbao", "vault-snapshot-old"),
				"spec": object{"template": object{"spec": object{"volumes": []any{
					object{"persistentVolumeClaim": object{"claimName": retainedOpenBaoSnapshotClaim}},
				}}}},
				"status": object{"conditions": []any{snapshotFluxTestCondition("Failed")}},
			}
			valueObject(job, "metadata")["ownerReferences"] = []any{
				object{"apiVersion": "batch/v1", "kind": "CronJob", "name": "vault-snapshot",
					"uid": text(cron, "metadata", "uid"), "controller": true},
			}
			if trial.change != nil {
				trial.change(job)
			}
			if got := terminalRetainedSnapshotJob(job, cron); got != trial.want {
				t.Fatalf("terminal history allowed = %v, want %v", got, trial.want)
			}
		})
	}
}
