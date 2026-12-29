package main

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	jsonpatch "gopkg.in/evanphx/json-patch.v4"
)

func rustFSReplayFixtureScope() rustFSReplayScope {
	const hash = "b9c9b9797f"
	return rustFSReplayScope{
		Pod: benchmarkResource{Name: "rustfs-" + hash + "-4rxnd", Namespace: rustFSNamespace, UID: rustFSFixtureUID(11)},
		Backup: rustFSBackupReceipt{
			Transfer:       benchmarkResource{Name: "offsite-fixture-child", Namespace: "velero", UID: rustFSFixtureUID(22)},
			Parent:         benchmarkResource{Name: "offsite-fixture", Namespace: "velero", UID: rustFSFixtureUID(21)},
			Repository:     benchmarkResource{Name: "offsite-fixture-repo", Namespace: "velero", UID: rustFSFixtureUID(23)},
			Location:       benchmarkResource{Name: "default", Namespace: "velero", UID: rustFSFixtureUID(24)},
			RepositorySpec: strings.Repeat("b", 64), LocationSpec: strings.Repeat("c", 64),
			Snapshot: strings.Repeat("a", 64), Bytes: 8326679726,
		},
		TemplateHash: hash,
	}
}

func TestRustFSReplaySizesScratchFromTheQualifiedExpandedBackup(t *testing.T) {
	const run = "12345678901"
	helper := "docker.io/velero/velero@sha256:" + strings.Repeat("a", 64)
	scope := rustFSReplayFixtureScope()
	scope.Backup.Bytes = 11 << 30
	if _, err := rustFSReplayAssets(run, scope, helper); err == nil {
		t.Fatal("an 11 GiB archive was accepted without a qualified expanded claim")
	}
	scope.ExpandedClaimCapacity = "20Gi"
	assets, err := rustFSReplayAssets(run, scope, helper)
	if err != nil {
		t.Fatalf("the qualified expanded archive was refused: %v", err)
	}
	if storage := text(assets.claim, "spec", "resources", "requests", "storage"); storage != "13Gi" {
		t.Fatalf("restore scratch request is %q, want 13Gi", storage)
	}
	scope.Backup.Bytes = (20 << 30) + 1
	if _, err := rustFSReplayAssets(run, scope, helper); err == nil {
		t.Fatal("an archive larger than the expanded claim was accepted")
	}
	scope.ExpandedClaimCapacity = "30Gi"
	if _, err := rustFSReplayAssets(run, scope, helper); err != nil {
		t.Fatalf("an archive that fits the grown claim was refused: %v", err)
	}
}

func TestRustFSReplayAssetsRestoreOnlyTheScopedDataPod(t *testing.T) {
	const run = "12345678901"
	const hash = "b9c9b9797f"
	const podName = "rustfs-" + hash + "-4rxnd"
	const restoreUID = "12345678-9abc-4def-8123-456789abcdef"
	helper := "docker.io/velero/velero@sha256:" + strings.Repeat("a", 64)
	scope := rustFSReplayFixtureScope()
	assets, err := rustFSReplayAssets(run, scope, helper)
	if err != nil {
		t.Fatal(err)
	}
	namespace := text(assets.namespace, "metadata", "name")
	restore := valueObject(assets.restore, "spec")
	if namespace != rustFSReplayNamespacePrefix+run ||
		text(assets.claim, "spec", "storageClassName") != "longhorn-v2" ||
		text(assets.claim, "spec", "resources", "requests", "storage") != "10Gi" ||
		text(restore, "backupName") != scope.Backup.Parent.Name || text(restore, "namespaceMapping", rustFSNamespace) != namespace ||
		!reflect.DeepEqual(value(restore, "includedResources"), []any{"pods"}) ||
		value(restore, "includeClusterResources") != false || value(restore, "restorePVs") != false ||
		text(restore, "labelSelector", "matchLabels", "pod-template-hash") != hash {
		t.Fatal("the restore may touch resources outside its isolated disposable V2 target")
	}
	for _, field := range []string{"ingressDeny", "egressDeny"} {
		if entries, _ := value(assets.network, "spec", field).([]any); len(entries) != 1 {
			t.Fatalf("the isolated namespace lacks its %s rule", field)
		}
	}

	var modifiers object
	if err := json.Unmarshal([]byte(text(assets.modifiers, "data", "rustfs-restore.json")), &modifiers); err != nil {
		t.Fatal(err)
	}
	rules, _ := value(modifiers, "resourceModifierRules").([]any)
	if len(rules) != 1 {
		t.Fatal("expected one scoped archive transform")
	}
	rule := rules[0].(object)
	if text(rule, "conditions", "resourceNameRegex") != "^"+podName+"$" ||
		text(rule, "conditions", "labelSelector", "matchLabels", "app") != rustFSWorkload {
		t.Fatal("the modifier is insufficiently scoped")
	}
	const archived = `{
		"apiVersion":"v1","kind":"Pod","metadata":{
			"name":"` + podName + `","namespace":"` + rustFSNamespace + `",
			"labels":{"app":"rustfs","pod-template-hash":"` + hash + `"},
			"annotations":{"fixture.example/example":"value"},
			"ownerReferences":[{"kind":"ReplicaSet","name":"archive-owner"}],"finalizers":["fixture.example/finalizer"]
		},
		"spec":{
			"serviceAccountName":"archive-account","nodeName":"archived-node",
			"initContainers":[{"name":"restore-wait","command":["/velero-restore-helper"],"args":["` + restoreUID + `"]},{"name":"archived"}],
			"containers":[{"name":"rustfs","image":"fixture","envFrom":[{"secretRef":{"name":"archive-secret"}}]}],
			"volumes":[{"name":"data","persistentVolumeClaim":{"claimName":"rustfs-data"}}]
		}
	}`
	patch := filesystemReplayFixturePatch(t, rule)
	result, err := patch.Apply([]byte(archived))
	if err != nil {
		t.Fatal(err)
	}
	var restored object
	if err := json.Unmarshal(result, &restored); err != nil {
		t.Fatal(err)
	}
	expected := rustFSReplayRestorePodSpec(helper)
	expected["initContainers"].([]any)[0].(object)["args"] = []any{restoreUID}
	want, err := json.Marshal(expected)
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(value(restored, "spec"))
	if err != nil || string(want) != string(got) ||
		!reflect.DeepEqual(value(restored, "metadata", "annotations"), object{}) ||
		!reflect.DeepEqual(value(restored, "metadata", "ownerReferences"), []any{}) ||
		!reflect.DeepEqual(value(restored, "metadata", "finalizers"), []any{}) {
		t.Fatal("archived execution, identity or resource references survived the transform")
	}
	if _, err := patch.Apply([]byte(strings.Replace(archived, "/velero-restore-helper", "/foreign", 1))); err == nil {
		t.Fatal("the transform accepted an unrecognized restore helper")
	}
}

func filesystemReplayFixturePatch(t *testing.T, rule object) jsonpatch.Patch {
	t.Helper()
	raw, _ := value(rule, "patches").([]any)
	ops := make([]object, 0, len(raw))
	for _, step := range raw {
		entry := step.(object)
		op := object{"op": text(entry, "operation"), "path": text(entry, "path")}
		if from := text(entry, "from"); from != "" {
			op["from"] = from
		}
		if encoded := text(entry, "value"); encoded != "" {
			var v any
			if err := json.Unmarshal([]byte(encoded), &v); err != nil {
				v = encoded
			}
			op["value"] = v
		}
		ops = append(ops, op)
	}
	data, err := json.Marshal(ops)
	if err != nil {
		t.Fatal(err)
	}
	patch, err := jsonpatch.DecodePatch(data)
	if err != nil {
		t.Fatal(err)
	}
	return patch
}
