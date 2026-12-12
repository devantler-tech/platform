package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestAuditReplayRecoveryRecordsOnlyTheReservedComparator(t *testing.T) {
	for _, trial := range []struct {
		name, drift string
		create      bool
	}{
		{name: "recover unbound"},
		{name: "recover in different namespace", drift: "different namespace UID"},
		{name: "recover unsafe mount", drift: "changed comparator mount"},
		{name: "create and bind before readback", create: true},
		{name: "create with invalid topology", create: true, drift: "wrong topology"},
	} {
		t.Run(trial.name, func(t *testing.T) {
			record := openBaoAuditReplayRecordFixture(t)
			snapshot := record.Evidence.Snapshot
			ns := openBaoAuditRestoreNamespacePrefix + record.Run
			uid := func(n int) string { return fmt.Sprintf("b286e4f7-51db-4bc1-aa4d-%012d", n) }
			for i, part := range []struct{ role, name, namespace string }{
				{"policy", ns, ""}, {"binding", ns, ""}, {"namespace", ns, ""}, {"network", ns, ns},
				{"restore-claim", openBaoAuditRestoreClaim, ns}, {"modifiers", ns + "-modifiers", "velero"}, {"restore", ns, "velero"},
				{"restore-reader", snapshot.Pod.Name, ns}, {"restored-pv", "pvc-" + uid(5), ""},
				{"restored-volume", "pvc-" + uid(5), "longhorn-system"}, {"original-claim", openBaoAuditOriginalClaim, ns},
			} {
				id := benchmarkResource{Name: part.name, Namespace: part.namespace, UID: uid(i + 1)}
				if err := record.Assets.record(record.Run, snapshot.Pod.Name, part.role, id); err != nil {
					t.Fatal(err)
				}
			}
			record.OriginalRebind = true
			if !trial.create {
				record.Pending = "comparator"
			}
			journalObject, err := record.manifest()
			if err != nil {
				t.Fatal(err)
			}
			assets, err := openBaoAuditRestoreAssets(record.Run, snapshot, "docker.io/velero/velero@sha256:"+record.HelperDigest)
			if err != nil {
				t.Fatal(err)
			}
			comparator, err := openBaoAuditComparePod(record.Run)
			if err != nil {
				t.Fatal(err)
			}
			setID := func(manifest object, id string) {
				meta := valueObject(manifest, "metadata")
				meta["uid"], meta["resourceVersion"] = id, "23"
			}
			namespace := assets.namespace
			setID(namespace, record.Assets["namespace"].UID)
			setID(journalObject, uid(12))
			setID(comparator, uid(13))
			namespace["status"] = object{"phase": "Active"}
			valueObject(comparator, "spec")["serviceAccountName"] = "default"
			nodeName := "prod-worker-1"
			node := object{"apiVersion": "v1", "kind": "Node", "metadata": object{
				"name": nodeName, "uid": uid(15), "resourceVersion": "24", "labels": object{
					"kubernetes.io/hostname": nodeName, "topology.kubernetes.io/region": "fixture",
					"topology.kubernetes.io/zone": "zone-1", openBaoAuditBaselineWorker: "true",
				},
			}}
			if trial.create {
				valueObject(comparator, "spec")["nodeName"] = nodeName
				labels := valueObject(comparator, "metadata", "labels")
				labels["topology.kubernetes.io/region"], labels["topology.kubernetes.io/zone"] = "fixture", "zone-1"
			}
			switch trial.drift {
			case "different namespace UID":
				setID(namespace, uid(14))
			case "changed comparator mount":
				value(comparator, "spec", "volumes").([]any)[0].(object)["persistentVolumeClaim"] =
					object{"claimName": openBaoAuditOriginalClaim, "readOnly": false}
			case "wrong topology":
				valueObject(comparator, "metadata", "labels")["topology.kubernetes.io/zone"] = "unknown"
			}
			journal := openBaoAuditReplayJournal{identity: benchmarkIdentity(journalObject), record: record}
			source := strings.Repeat("c", 40)
			if trial.create {
				source = record.Source
			}
			podCreated := !trial.create
			writes := 0
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if program == "git" {
					return []byte(source + "\trefs/heads/main\n"), nil
				}
				if program == "kubectl" && len(args) >= 5 {
					kind, name := args[3], args[4]
					if args[2] == "get" {
						if kind == "pod" && !podCreated {
							return nil, nil
						}
						fixtures := map[string]object{"pod": comparator, "namespace": namespace, "configmap": journalObject, "node": node}
						if item := fixtures[kind]; item != nil && name == text(item, "metadata", "name") {
							return json.Marshal(item)
						}
					}
					if args[2] == "create" && trial.create && !podCreated {
						var submitted object
						if err := json.Unmarshal(data, &submitted); err != nil || text(submitted, "metadata", "name") != openBaoAuditCompareName ||
							value(submitted, "spec", "nodeName") != nil || journal.record.Pending != "comparator" {
							t.Fatalf("unexpected comparator create: %v", err)
						}
						setID(submitted, uid(13))
						podCreated = true
						return json.Marshal(submitted)
					}
					if args[2] == "patch" && kind == "configmap" && name == journal.identity.Name {
						var changes []object
						if err := json.Unmarshal(data, &changes); err != nil || len(changes) != 3 || text(changes[2], "path") != "/data/record" {
							t.Fatalf("unexpected journal patch: %s", data)
						}
						valueObject(journalObject, "data")["record"] = text(changes[2], "value")
						writes++
						return nil, nil
					}
				}
				t.Fatalf("unexpected command: %s %v", program, args)
				return nil, nil
			}}
			reservations := 0
			if trial.create {
				desired, err := openBaoAuditComparePod(record.Run)
				if err != nil {
					t.Fatal(err)
				}
				err = journal.createAsset(t.Context(), c, openBaoAuditReplayAsset{"comparator", "pod", desired})
				reservations = 1
				if (err != nil) != (trial.drift != "") {
					t.Fatalf("unexpected created comparator validation: %v", err)
				}
			} else {
				err = journal.recoverPendingAsset(t.Context(), c, source)
				if (err != nil) != (trial.drift != "") {
					t.Fatalf("unexpected pending comparator validation: %v", err)
				}
			}
			if trial.drift == "" {
				if writes != reservations+1 || journal.record.Pending != "" || journal.record.Source != record.Source ||
					journal.record.Assets["comparator"] != benchmarkIdentity(comparator) {
					t.Fatal("the exact comparator was not recorded for handback")
				}
			} else if writes != reservations || journal.record.Pending != "comparator" {
				t.Fatal("an unrelated or writable comparator was accepted")
			}
		})
	}
}
