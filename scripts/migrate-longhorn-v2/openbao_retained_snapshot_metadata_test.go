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
