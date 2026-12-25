package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestOpenBaoAuditRestoreReplacesAllArchivedComputeAndOnlyRestoresAudit(t *testing.T) {
	const run = "12345678901"
	snapshot := openBaoAuditSnapshot{
		Backup:      benchmarkResource{Name: "openbao-audit-openbao-2-12345678902", Namespace: "velero"},
		Pod:         benchmarkResource{Name: "openbao-2", Namespace: "openbao"},
		ParentPhase: "Completed", Bytes: 22 * recoveryGiB,
	}
	helper := "docker.io/velero/velero@sha256:" + strings.Repeat("a", 64)
	assets, err := openBaoAuditRestoreAssets(run, snapshot, helper)
	if err != nil {
		t.Fatal(err)
	}
	if text(assets.namespace, "metadata", "labels", "pod-security.kubernetes.io/enforce") != "restricted" ||
		text(assets.claim, "spec", "storageClassName") != "longhorn-v2" ||
		text(assets.claim, "spec", "resources", "requests", "storage") != "24Gi" ||
		value(assets.restore, "spec", "restorePVs") != false || value(assets.restore, "spec", "includeClusterResources") != false ||
		text(assets.restore, "spec", "backupName") != snapshot.Backup.Name {
		t.Fatal("the isolated restore target does not have the exact scope")
	}
	assertList(t, assets.restore, []string{"pods"}, "includedResources")
	var modifiers object
	if err := json.Unmarshal([]byte(text(assets.modifiers, "data", "audit-restore.json")), &modifiers); err != nil {
		t.Fatal(err)
	}
	rules, _ := value(modifiers, "resourceModifierRules").([]any)
	if len(rules) != 1 {
		t.Fatal("expected one scoped archived-Pod transform")
	}
	rule := rules[0].(object)
	if text(rule, "conditions", "resourceNameRegex") != "^openbao-2$" ||
		text(rule, "conditions", "labelSelector", "matchLabels", openBaoAuditPodLabel) != snapshot.Pod.Name {
		t.Fatal("the modifier can affect a foreign archived Pod")
	}
	patches, _ := value(rule, "patches").([]any)
	var repairedSpec object
	paths := map[string]string{}
	for _, raw := range patches {
		patch := raw.(object)
		paths[text(patch, "path")] = text(patch, "operation")
		if text(patch, "path") == "/spec" {
			if err := json.Unmarshal([]byte(text(patch, "value")), &repairedSpec); err != nil {
				t.Fatal(err)
			}
		}
	}
	volumes, _ := value(repairedSpec, "volumes").([]any)
	if paths["/spec"] != "replace" || paths["/metadata/ownerReferences"] != "add" ||
		value(repairedSpec, "automountServiceAccountToken") != false || len(volumes) != 1 ||
		text(volumes[0].(object), "name") != "audit" || text(volumes[0].(object), "persistentVolumeClaim", "claimName") != "restored-audit" {
		t.Fatal("archived credentials or unrelated data could reach the restore Pod")
	}
	snapshot.ParentPhase = "PartiallyFailed"
	if _, err := openBaoAuditRestoreAssets(run, snapshot, helper); err == nil {
		t.Fatal("a mixed historical backup cannot authorize the dedicated replay")
	}
}

func TestOpenBaoAuditRestoreFenceSeparatesVeleroFromTheReadOnlyComparator(t *testing.T) {
	const run = "12345678901"
	const executor = "workflow-audit-fixture"
	snapshot := openBaoAuditSnapshot{
		Backup:      benchmarkResource{Name: "openbao-audit-openbao-2-12345678902", Namespace: "velero"},
		Pod:         benchmarkResource{Name: "openbao-2", Namespace: "openbao"},
		ParentPhase: "Completed", Bytes: 22 * recoveryGiB,
	}
	helper := "docker.io/velero/velero@sha256:" + strings.Repeat("a", 64)
	policy, binding, err := openBaoAuditRestoreFence(run, snapshot, helper, executor)
	if err != nil {
		t.Fatal(err)
	}
	if text(policy, "spec", "failurePolicy") != "Fail" ||
		text(binding, "spec", "policyName") != "openbao-audit-restore-"+run {
		t.Fatal("the isolated Pod rule must fail closed")
	}
	assertList(t, binding, []string{"Deny"}, "validationActions")
	for _, field := range []string{"namespaceSelector", "objectSelector"} {
		if selector, ok := value(policy, "spec", "matchConstraints", field).(object); !ok || len(selector) != 0 {
			t.Fatalf("the admission policy must declare the API's empty %s default", field)
		}
	}
	parsed, err := json.Marshal(value(policy, "spec", "validations"))
	if err != nil {
		t.Fatal(err)
	}
	for _, mustCheck := range []string{"velero-server", executor, "restored-audit", "restore-wait", "c.envFrom", "c.lifecycle",
		"audit-restored", "readOnlyRootFilesystem", "original-audit", "compare-audit", "verify_openbao_audit_replay", "fsGroup"} {
		if !strings.Contains(string(parsed), mustCheck) {
			t.Fatalf("the admission rule does not bind %s", mustCheck)
		}
	}
	for _, invalid := range []string{"", "system:serviceaccount:velero:velero-server", "fixture\nactor"} {
		if _, _, err := openBaoAuditRestoreFence(run, snapshot, helper, invalid); err == nil {
			t.Fatal("an absent, malformed or shared comparator identity was accepted")
		}
	}
	snapshot.Backup.Name = "velero-daily-full"
	if _, _, err := openBaoAuditRestoreFence(run, snapshot, helper, executor); err == nil {
		t.Fatal("a foreign archive cannot install a restore fence")
	}
}
