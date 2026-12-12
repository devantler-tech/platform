package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestAuditReplayRecoveryRecordsOnlyTheReservedComparator(t *testing.T) {
	for _, drift := range []string{"", "different namespace UID", "changed comparator mount"} {
		t.Run(drift, func(t *testing.T) {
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
			record.OriginalRebind, record.Pending = true, "comparator"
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
			switch drift {
			case "different namespace UID":
				setID(namespace, uid(14))
			case "changed comparator mount":
				value(comparator, "spec", "volumes").([]any)[0].(object)["persistentVolumeClaim"] =
					object{"claimName": openBaoAuditOriginalClaim, "readOnly": false}
			}
			journal := openBaoAuditReplayJournal{identity: benchmarkIdentity(journalObject), record: record}
			source := strings.Repeat("c", 40)
			writes := 0
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if program == "git" {
					return []byte(source + "\trefs/heads/main\n"), nil
				}
				if program == "kubectl" && len(args) >= 5 {
					kind, name := args[3], args[4]
					if args[2] == "get" {
						fixtures := map[string]object{"pod": comparator, "namespace": namespace, "configmap": journalObject}
						if item := fixtures[kind]; item != nil && name == text(item, "metadata", "name") {
							return json.Marshal(item)
						}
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
			err = journal.recoverPendingAsset(t.Context(), c, source)
			if drift == "" {
				if err != nil || writes != 1 || journal.record.Pending != "" || journal.record.Source != record.Source ||
					journal.record.Assets["comparator"] != benchmarkIdentity(comparator) {
					t.Fatalf("the exact comparator was not recorded for handback: %v", err)
				}
			} else if err == nil || writes != 0 || journal.record.Pending != "comparator" {
				t.Fatal("an unrelated or writable comparator was accepted")
			}
		})
	}
}
