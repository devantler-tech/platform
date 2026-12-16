package main

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestPrometheusArchiveRestoreReplacesTheEntireArchivedPodSpec(t *testing.T) {
	archive := corootPrometheusOffsiteArchive{
		Pod: benchmarkResource{
			Name: "coroot-prometheus-696cfbb9d5-sr99l", Namespace: corootPrometheusNamespace,
			UID: "5f906c53-29b6-46ce-be09-13f92d2e6856",
		},
	}
	archive.Backup.Parent = benchmarkResource{Name: "daily-offsite-123", Namespace: "velero",
		UID: "5c71ff5a-446e-4e31-804e-6cc92f9cc7ac"}
	archive.Backup.Transfer = benchmarkResource{Name: "offsite-transfer", Namespace: "velero", UID: prometheusTestIdentity("", 60).UID}
	archive.Backup.Repository = benchmarkResource{Name: "offsite-repo", Namespace: "velero", UID: prometheusTestIdentity("", 61).UID}
	archive.Backup.Location = benchmarkResource{Name: "default", Namespace: "velero", UID: prometheusTestIdentity("", 62).UID}
	archive.Backup.LocationSpec = strings.Repeat("b", 64)
	archive.Backup.RepositorySpec = strings.Repeat("c", 64)
	archive.Backup.Snapshot = strings.Repeat("d", 32)
	archive.Backup.Bytes = 7 * recoveryGiB
	helper := "docker.io/velero/velero@sha256:" + strings.Repeat("a", 64)
	assets, err := corootPrometheusOffsiteAssets("12345678901", archive, helper)
	if err != nil {
		t.Fatal(err)
	}
	name := corootPrometheusReplayPrefix + "12345678901"
	if got := text(assets.claim, "spec", "resources", "requests", "storage"); got != "9Gi" ||
		text(assets.claim, "spec", "storageClassName") != "longhorn-v2" ||
		text(assets.restore, "spec", "namespaceMapping", corootPrometheusNamespace) != name ||
		value(assets.restore, "spec", "restorePVs") != false ||
		value(assets.restore, "spec", "includeClusterResources") != false {
		t.Fatalf("unexpected restore or claim input")
	}
	if !reflect.DeepEqual(value(assets.restore, "spec", "includedResources"), []any{"pods"}) ||
		!reflect.DeepEqual(value(assets.restore, "spec", "labelSelector", "matchLabels"),
			object{"app.kubernetes.io/name": corootPrometheusDeployment, "pod-template-hash": "696cfbb9d5"}) {
		t.Fatal("restore can select a peer workload")
	}
	var modifier struct {
		ResourceModifierRules []struct {
			Conditions object
			Patches    []object
		}
	}
	if err := json.Unmarshal([]byte(text(assets.modifiers, "data", "prometheus-restore.json")), &modifier); err != nil {
		t.Fatal(err)
	}
	if len(modifier.ResourceModifierRules) != 1 {
		t.Fatal("archive modifier is not scoped to one Pod")
	}
	rule := modifier.ResourceModifierRules[0]
	if text(rule.Conditions, "resourceNameRegex") != "^"+archive.Pod.Name+"$" ||
		!reflect.DeepEqual(value(rule.Conditions, "namespaces"), []any{corootPrometheusNamespace}) {
		t.Fatal("archive modifier can target a different Pod")
	}
	for _, patch := range rule.Patches {
		if text(patch, "path") != "/spec" || text(patch, "operation") != "replace" {
			continue
		}
		var spec object
		if err := json.Unmarshal([]byte(text(patch, "value")), &spec); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(spec, corootPrometheusOffsiteTransferSpec(helper)) ||
			value(spec, "automountServiceAccountToken") != false || value(spec, "enableServiceLinks") != false {
			t.Fatal("recovered process can inherit production Pod settings")
		}
		return
	}
	t.Fatal("archive modifier did not replace the PodSpec")
}
