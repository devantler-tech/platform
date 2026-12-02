package main

import (
	"reflect"
	"testing"
)

func TestPairedRestoreHoldPlanIsRestrictedToTheRun(t *testing.T) {
	const run = "1234"
	const namespace = "portal-recovery-1234"
	plan, err := pairedRestoreHoldPlan(run)
	if err != nil {
		t.Fatal(err)
	}
	if str(plan, "apiVersion") != "v1" || str(plan, "kind") != "List" {
		t.Fatal("paired restore plan is not a Kubernetes List")
	}
	items, ok := plan["items"].([]object)
	if !ok || len(items) != 5 {
		t.Fatal("expected exactly the isolated namespace, policy and reader authority")
	}
	byKind := make(map[string]object, len(items))
	for _, item := range items {
		kind := str(item, "kind")
		if byKind[kind] != nil || str(item, "metadata", "labels", ownerKey) != run {
			t.Fatalf("%s is repeated or has a foreign owner", kind)
		}
		if kind != "Namespace" && str(item, "metadata", "namespace") != namespace {
			t.Fatalf("%s escapes the paired restore namespace", kind)
		}
		byKind[kind] = item
	}
	if ns := byKind["Namespace"]; str(ns, "metadata", "name") != namespace ||
		str(ns, "metadata", "labels", "pod-security.kubernetes.io/enforce") != "restricted" {
		t.Fatal("paired restore namespace is not subject to restricted pod security")
	}
	policy := byKind["CiliumNetworkPolicy"]
	if str(policy, "metadata", "name") != "restore-isolation" ||
		!reflect.DeepEqual(policy["spec"], obj(t, `{
			"endpointSelector": {},
			"enableDefaultDeny": {"ingress":true,"egress":true},
			"ingressDeny": [{"fromEntities":["ingress","world"]}],
			"egressDeny": [{"toEndpoints":[
				{"matchLabels":{"k8s:io.kubernetes.pod.namespace":"business-site"}},
				{"matchLabels":{"k8s:io.kubernetes.pod.namespace":"customer-identity"}}
			]}]
		}`)) {
		t.Fatal("paired restore isolation must deny ingress and access to both production namespaces")
	}
	account := byKind["ServiceAccount"]
	name := str(account, "metadata", "name")
	if name == "" || account["automountServiceAccountToken"] != false {
		t.Fatal("recovery reader must use an explicit token projection")
	}
	role := byKind["Role"]
	expected := obj(t, `{"rules":[
		{"apiGroups":[""],"resources":["services"],"resourceNames":["portal-restore-rw","accounts-restore"],"verbs":["get"]},
		{"apiGroups":["postgresql.cnpg.io"],"resources":["clusters"],"resourceNames":["portal-restore","identity-restore"],"verbs":["get"]},
		{"apiGroups":["cilium.io"],"resources":["ciliumnetworkpolicies"],"resourceNames":["restore-isolation"],"verbs":["get"]}
	]}`)
	if !reflect.DeepEqual(role["rules"], expected["rules"]) {
		t.Fatal("recovery reader needs only named read access to the restored pair and isolation policy")
	}
	binding := byKind["RoleBinding"]
	if !reflect.DeepEqual(binding["subjects"], []any{object{"kind": "ServiceAccount", "name": name, "namespace": namespace}}) ||
		!reflect.DeepEqual(binding["roleRef"], object{"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": str(role, "metadata", "name")}) {
		t.Fatal("recovery reader authority was not bound exclusively to the run service account")
	}
}

func TestPairedRestoreHoldPlanRejectsInvalidRunNames(t *testing.T) {
	for _, run := range []string{"", "0", "01234", "other-run", "../production", "123456789012345678901"} {
		if plan, err := pairedRestoreHoldPlan(run); err == nil || plan != nil {
			t.Fatal("an invalid run produced a paired restore plan")
		}
	}
}

func TestPairedRestoreNamespaceReaderBelongsToTheInstalledNamespace(t *testing.T) {
	const run = "1234"
	const name = "portal-recovery-1234"
	const uid = "10000000-0000-4000-8000-000000000001"
	const namespace = `{
		"apiVersion":"v1","kind":"Namespace",
		"metadata":{"name":"portal-recovery-1234","uid":"10000000-0000-4000-8000-000000000001","labels":{
			"platform.devantler.tech/restore-proof-run":"1234","pod-security.kubernetes.io/enforce":"restricted",
			"app.kubernetes.io/managed-by":"github-actions"
		}},
		"status":{"phase":"Active"}
	}`
	for _, trial := range []struct {
		name string
		edit func(object)
	}{
		{"wrong namespace", func(o object) { o["name"] = "business-site" }},
		{"wrong run", func(o object) { o["labels"].(object)[ownerKey] = "2345" }},
		{"wrong manager", func(o object) { o["labels"].(object)["app.kubernetes.io/managed-by"] = "other" }},
		{"missing restricted admission", func(o object) { delete(o["labels"].(object), "pod-security.kubernetes.io/enforce") }},
		{"invalid UID", func(o object) { o["uid"] = "invalid" }},
		{"deleting namespace", func(o object) { o["deletionTimestamp"] = "2026-12-01T10:00:00Z" }},
		{"exact active namespace", nil},
	} {
		t.Run(trial.name, func(t *testing.T) {
			original := obj(t, namespace)
			if trial.edit != nil {
				trial.edit(original["metadata"].(object))
			}
			plan, err := pairedRestoreNamespaceReader(run, original)
			if trial.edit != nil {
				if err == nil || plan != nil {
					t.Fatal("foreign or deleting namespace gained reader authority")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			items, ok := plan["items"].([]object)
			if !ok || len(items) != 2 || str(items[0], "kind") != "ClusterRole" || str(items[1], "kind") != "ClusterRoleBinding" {
				t.Fatal("reader plan must contain only one cluster role and its binding")
			}
			for _, item := range items {
				owners := value(item, "metadata", "ownerReferences")
				expected := []any{object{"apiVersion": "v1", "kind": "Namespace", "name": name, "uid": uid}}
				if str(item, "metadata", "name") != name || str(item, "metadata", "namespace") != "" ||
					str(item, "metadata", "labels", ownerKey) != run || !reflect.DeepEqual(owners, expected) {
					t.Fatal("cluster reader authority must be owned by the exact namespace UID")
				}
			}
			if !reflect.DeepEqual(items[0]["rules"], []any{object{
				"apiGroups": []any{""}, "resources": []any{"namespaces"}, "resourceNames": []any{name}, "verbs": []any{"get"},
			}}) {
				t.Fatal("cluster role granted more than a named namespace read")
			}
			if !reflect.DeepEqual(items[1]["subjects"], []any{object{"kind": "ServiceAccount", "name": "removal-replay", "namespace": name}}) ||
				!reflect.DeepEqual(items[1]["roleRef"], object{"apiGroup": "rbac.authorization.k8s.io", "kind": "ClusterRole", "name": name}) {
				t.Fatal("cluster role was not granted only to the recovery reader")
			}
		})
	}
}
