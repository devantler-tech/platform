package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestAuditReplayJournalsFailedRestoreAllocation(t *testing.T) {
	record := openBaoAuditReplayRecordFixture(t)
	snapshot := record.Evidence.Snapshot
	helper := "docker.io/velero/velero@sha256:" + record.HelperDigest
	assets, err := openBaoAuditRestoreAssets(record.Run, snapshot, helper)
	if err != nil {
		t.Fatal(err)
	}
	ns := openBaoAuditRestoreNamespacePrefix + record.Run
	uid := func(n int) string { return fmt.Sprintf("b286e4f7-51db-4bc1-aa4d-%012d", n) }
	for i, part := range []struct{ role, name, namespace string }{
		{"policy", ns, ""}, {"binding", ns, ""}, {"namespace", ns, ""}, {"network", ns, ns},
		{"restore-claim", openBaoAuditRestoreClaim, ns}, {"modifiers", ns + "-modifiers", "velero"}, {"restore", ns, "velero"},
	} {
		id := benchmarkResource{Name: part.name, Namespace: part.namespace, UID: uid(i + 1)}
		if err := record.Assets.record(record.Run, snapshot.Pod.Name, part.role, id); err != nil {
			t.Fatal(err)
		}
	}
	addID := func(manifest object, id string) object {
		metadata := valueObject(manifest, "metadata")
		metadata["uid"], metadata["resourceVersion"] = id, "23"
		return manifest
	}
	parent := addID(cloneBenchmarkProbeObject(t, assets.restore), record.Assets["restore"].UID)
	parent["status"] = object{"phase": "Failed"}
	reader := addID(openBaoAuditRestoreReader(record.Run, snapshot, helper, record.Assets["restore"]), uid(8))
	valueObject(reader, "spec")["serviceAccountName"] = "default"
	reader["status"] = object{"phase": "Failed"}
	claimID := record.Assets["restore-claim"]
	claim := addID(cloneBenchmarkProbeObject(t, assets.claim), claimID.UID)
	claim["status"] = object{"phase": "Pending"}
	backend := "pvc-" + claimID.UID
	pv := addID(object{"apiVersion": "v1", "kind": "PersistentVolume", "metadata": object{"name": backend},
		"status": object{"phase": "Bound"}, "spec": object{
			"volumeMode": "Filesystem", "accessModes": []any{"ReadWriteOnce"}, "storageClassName": "longhorn-v2",
			"capacity": object{"storage": "3Gi"}, "persistentVolumeReclaimPolicy": "Retain",
			"csi":      object{"driver": "driver.longhorn.io", "volumeHandle": backend},
			"claimRef": object{"uid": claimID.UID, "namespace": ns, "name": claimID.Name},
		}}, uid(9))
	volume := addID(object{"apiVersion": "longhorn.io/v1beta2", "kind": "Volume",
		"metadata": object{"name": backend, "namespace": "longhorn-system"},
		"spec":     object{"dataEngine": "v1", "size": "3221225472"}, "status": object{
			"kubernetesStatus": object{"namespace": ns, "pvcName": claimID.Name, "pvName": backend},
		}}, uid(10))
	cm, err := record.manifest()
	if err != nil {
		t.Fatal(err)
	}
	addID(cm, uid(11))
	journal := openBaoAuditReplayJournal{identity: benchmarkIdentity(cm), record: record}
	recoverySource := strings.Repeat("c", 40)
	writes := 0
	c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
		if program == "git" {
			return []byte(recoverySource + "\trefs/heads/main\n"), nil
		}
		if program != "kubectl" || len(args) < 5 {
			t.Fatalf("unexpected command: %s %v", program, args)
		}
		if args[2] == "patch" && args[3] == "configmap" && args[4] == journal.identity.Name {
			var changes []object
			if err := json.Unmarshal(data, &changes); err != nil || len(changes) != 3 ||
				text(changes[2], "path") != "/data/record" {
				t.Fatalf("unexpected journal patch: %s", data)
			}
			valueObject(cm, "data")["record"] = text(changes[2], "value")
			writes++
			return nil, nil
		}
		if args[2] == "get" {
			fixtures := map[string]object{"configmap": cm, "restores.velero.io": parent, "pod": reader,
				"persistentvolumeclaim": claim, "persistentvolume": pv, "volumes.longhorn.io": volume}
			if fixture := fixtures[args[3]]; fixture != nil && args[4] == text(fixture, "metadata", "name") {
				return json.Marshal(fixture)
			}
		}
		t.Fatalf("unexpected operation: %v", args)
		return nil, nil
	}}
	allocated, err := journal.observeRestoreAllocation(t.Context(), c, assets, recoverySource)
	if err != nil || allocated || writes != 1 || journal.record.Assets["restore-reader"] != benchmarkIdentity(reader) {
		t.Fatalf("failed restore reader was not recorded before binding: allocated=%t writes=%d error=%v", allocated, writes, err)
	}
	valueObject(claim, "spec")["volumeName"] = backend
	claim["status"] = object{"phase": "Bound", "capacity": object{"storage": "3Gi"}}
	if _, err := journal.observeRestoreAllocation(t.Context(), c, assets, recoverySource); err == nil || writes != 1 ||
		journal.record.Assets["restored-pv"].UID != "" {
		t.Fatal("foreign V1 storage was adopted or partial backend custody was left behind")
	}
	valueObject(volume, "spec")["dataEngine"] = "v2"
	allocated, err = journal.observeRestoreAllocation(t.Context(), c, assets, recoverySource)
	if err != nil || !allocated || writes != 2 || journal.record.Source != record.Source ||
		journal.record.Assets["restored-pv"] != benchmarkIdentity(pv) || journal.record.Assets["restored-volume"] != benchmarkIdentity(volume) {
		t.Fatalf("the failed transfer's exact scratch backend was not journaled atomically: allocated=%t writes=%d error=%v", allocated, writes, err)
	}
}
