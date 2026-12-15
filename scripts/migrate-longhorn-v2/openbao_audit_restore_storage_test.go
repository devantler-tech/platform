package main

import (
	"strings"
	"testing"
)

func TestOpenBaoAuditRestoredClaimRequiresFreshOwnedV2Storage(t *testing.T) {
	const run = "12345678901"
	const sourceUID, restoredUID = "4d1f87cc-102d-4c85-8e38-99eda52de980", "5d1f87cc-102d-4c85-8e38-99eda52de980"
	snapshot := openBaoAuditSnapshot{
		Backup:      benchmarkResource{Name: "openbao-audit-openbao-2-12345678902", Namespace: "velero"},
		Claim:       benchmarkResource{UID: sourceUID},
		Pod:         benchmarkResource{Name: "openbao-2", Namespace: "openbao"},
		ParentPhase: "Completed", Bytes: 22 * recoveryGiB,
	}
	for _, tt := range []struct {
		name   string
		change func(object)
	}{
		{name: "exact V2 scratch"},
		{name: "serving identity", change: func(claim object) { valueObject(claim, "metadata")["uid"] = sourceUID }},
		{name: "foreign owner", change: func(claim object) { valueObject(claim, "metadata", "labels")[openBaoAuditRestoreOwner] = "12345678900" }},
		{name: "foreign provisioner", change: func(claim object) { valueObject(claim, "spec")["storageClassName"] = "hcloud" }},
		{name: "foreign volume", change: func(claim object) { valueObject(claim, "spec")["volumeName"] = "pvc-" + sourceUID }},
		{name: "clone", change: func(claim object) {
			valueObject(claim, "spec")["dataSource"] = object{"kind": "PersistentVolumeClaim", "name": "other"}
		}},
		{name: "mis-sized", change: func(claim object) { valueObject(claim, "status", "capacity")["storage"] = "25Gi" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assets, err := openBaoAuditRestoreAssets(run, snapshot, "docker.io/velero/velero@sha256:"+strings.Repeat("a", 64))
			if err != nil {
				t.Fatal(err)
			}
			desired := assets.claim
			claim := cloneBenchmarkProbeObject(t, desired)
			meta := valueObject(claim, "metadata")
			meta["uid"], meta["resourceVersion"] = restoredUID, "10"
			valueObject(claim, "spec")["volumeName"] = "pvc-" + restoredUID
			claim["status"] = object{"phase": "Bound", "capacity": object{"storage": "24Gi"}}
			if tt.change != nil {
				tt.change(claim)
			}
			if got := openBaoAuditRestoredClaimMatches(claim, desired, snapshot); got != (tt.change == nil) {
				t.Fatalf("unexpected isolated claim qualification: %t", got)
			}
		})
	}
}
