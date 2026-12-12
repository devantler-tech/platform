package main

import (
	"strings"
	"testing"
)

func TestOpenBaoAuditRestoreRejectsScopeAndIdentityDrift(t *testing.T) {
	const run = "12345678901"
	const uid = "4d1f87cc-102d-4c85-8e38-99eda52de980"
	snapshot := openBaoAuditSnapshot{
		Backup:      benchmarkResource{Name: "openbao-audit-openbao-2-12345678902", Namespace: "velero"},
		Pod:         benchmarkResource{Name: "openbao-2", Namespace: "openbao"},
		ParentPhase: "Completed", Bytes: recoveryGiB,
	}
	for _, tt := range []struct {
		name   string
		change func(object)
	}{
		{name: "exact admitted scope"},
		{name: "substituted restore", change: func(o object) { valueObject(o, "metadata")["uid"] = "9d1f87cc-102d-4c85-8e38-99eda52de980" }},
		{name: "different backup", change: func(o object) { valueObject(o, "spec")["backupName"] = "regular-backup" }},
		{name: "goes to production", change: func(o object) { valueObject(o, "spec", "namespaceMapping")["openbao"] = "openbao" }},
		{name: "restore hook", change: func(o object) { valueObject(o, "spec")["hooks"] = object{} }},
		{name: "restore unrelated resources", change: func(o object) { valueObject(o, "spec")["includedResources"] = []any{"pods", "secrets"} }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assets, err := openBaoAuditRestoreAssets(run, snapshot, "docker.io/velero/velero@sha256:"+strings.Repeat("a", 64))
			if err != nil {
				t.Fatal(err)
			}
			restore := cloneBenchmarkProbeObject(t, assets.restore)
			meta := valueObject(restore, "metadata")
			meta["uid"], meta["resourceVersion"] = uid, "8"
			id := benchmarkIdentity(restore)
			if tt.change != nil {
				tt.change(restore)
			}
			if got := openBaoAuditRestoreMatches(restore, assets.restore, id); got != (tt.change == nil) {
				t.Fatalf("unexpected isolated restore qualification: %t", got)
			}
		})
	}
}

func TestOpenBaoAuditReaderProvesExactLiveRestore(t *testing.T) {
	const run = "12345678901"
	const restoreUID = "4d1f87cc-102d-4c85-8e38-99eda52de980"
	const podUID = "a0da112f-ec61-4db4-b55c-2ca123ba2dce"
	const marker = "OPENBAO_AUDIT_RESTORE=READABLE\n"
	snapshot := openBaoAuditSnapshot{
		Backup: benchmarkResource{Name: "openbao-audit-openbao-2-12345678902", Namespace: "velero"},
		Pod:    benchmarkResource{Name: "openbao-2", Namespace: "openbao"},
	}
	ns := openBaoAuditRestoreNamespacePrefix + run
	restore := benchmarkResource{Name: ns, Namespace: "velero", UID: restoreUID}
	helper := "docker.io/velero/velero@sha256:" + strings.Repeat("a", 64)
	node := object{"apiVersion": "v1", "kind": "Node", "metadata": object{"name": "fixture-worker", "uid": "a793dd49-9294-4755-9345-2bd4b0d1c402",
		"resourceVersion": "41", "labels": object{"kubernetes.io/hostname": "fixture-worker", "topology.kubernetes.io/zone": "fixture-zone"}}}
	desired := openBaoAuditRestoreReader(run, snapshot, helper, restore)
	if text(desired, "metadata", "name") != snapshot.Pod.Name {
		t.Fatal("the reader lost the archived Pod's identity")
	}
	for _, tt := range []struct {
		name   string
		change func(object)
		raw    string
	}{
		{name: "exact running reader", raw: marker},
		{name: "substituted reader", raw: marker, change: func(o object) { valueObject(o, "metadata")["uid"] = restoreUID }},
		{name: "foreign node", raw: marker, change: func(o object) { valueObject(o, "spec")["nodeName"] = "foreign-worker" }},
		{name: "wrong actual restore argument", raw: marker, change: func(o object) {
			value(o, "spec", "initContainers").([]any)[0].(object)["args"] = []any{podUID}
		}},
		{name: "restarted verifier", raw: marker, change: func(o object) {
			value(o, "status", "containerStatuses").([]any)[0].(object)["restartCount"] = float64(1)
		}},
		{name: "exited reader", raw: marker, change: func(o object) { valueObject(o, "status")["phase"] = "Succeeded" }},
		{name: "unverified reader", raw: ""},
		{name: "unexpected process output", raw: marker + "extra\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pod := cloneBenchmarkProbeObject(t, desired)
			meta := valueObject(pod, "metadata")
			meta["uid"], meta["resourceVersion"] = podUID, "33"
			valueObject(pod, "metadata", "labels")["topology.kubernetes.io/zone"] = "fixture-zone"
			spec := valueObject(pod, "spec")
			spec["nodeName"], spec["serviceAccountName"] = "fixture-worker", "default"
			pod["status"] = object{"phase": "Running", "conditions": []any{object{"type": "Ready", "status": "True"}},
				"containerStatuses": []any{object{"name": "verify", "containerID": "containerd://test-container", "ready": true, "restartCount": float64(0),
					"state": object{"running": object{"startedAt": "2026-12-05T22:32:45Z"}}}}}
			identity := benchmarkIdentity(pod)
			if tt.change != nil {
				tt.change(pod)
			}
			if got := openBaoAuditReaderMatches(pod, desired, node, identity, []byte(tt.raw), marker); got != (tt.name == "exact running reader") {
				t.Fatalf("unexpected reader qualification: %t", got)
			}
		})
	}
}
