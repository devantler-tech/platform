package main

import (
	"testing"

	"github.com/devantler-tech/platform/internal/namespaceinventory"
)

func TestAuditReplayNamespaceRetirementAllowsOnlyNativeAndOwnedContents(t *testing.T) {
	const ns = "openbao-audit-restore-71234567890"
	network := benchmarkResource{Name: ns, Namespace: ns, UID: "9d1f87cc-102d-4c85-8e38-99eda52de980"}
	owned := namespaceinventory.Binding{Name: ns, Namespace: ns, UID: network.UID, Kind: "CiliumNetworkPolicy", Resource: "ciliumnetworkpolicies.cilium.io"}
	native := []namespaceinventory.Binding{
		{Name: "default", Namespace: ns, UID: "default-uid", Kind: "ServiceAccount", Resource: "serviceaccounts"},
		{Name: "kube-root-ca.crt", Namespace: ns, UID: "ca-uid", Kind: "ConfigMap", Resource: "configmaps"},
		{Name: "audit-replay.19", Namespace: ns, UID: "event-uid", Kind: "Event", Resource: "events.events.k8s.io"},
		{Name: "default-limitrange", Namespace: ns, UID: "limit-uid", Kind: "LimitRange", Resource: "limitranges"},
		{Name: "default-resourcequota", Namespace: ns, UID: "quota-uid", Kind: "ResourceQuota", Resource: "resourcequotas"},
		{Name: "default-deny", Namespace: ns, UID: "cilium-deny-uid", Kind: "CiliumNetworkPolicy", Resource: "ciliumnetworkpolicies.cilium.io"},
		{Name: "default-deny", Namespace: ns, UID: "network-deny-uid", Kind: "NetworkPolicy", Resource: "networkpolicies.networking.k8s.io"},
		{Name: "allow-dns", Namespace: ns, UID: "dns-uid", Kind: "CiliumNetworkPolicy", Resource: "ciliumnetworkpolicies.cilium.io"},
		{Name: "allow-cnpg-operator", Namespace: ns, UID: "cnpg-uid", Kind: "CiliumNetworkPolicy", Resource: "ciliumnetworkpolicies.cilium.io"},
	}
	if !knownOpenBaoAuditNamespaceContents(append([]namespaceinventory.Binding{owned}, native...), network) {
		t.Fatal("the owned network denial and default resources should permit scope retirement")
	}
	if knownOpenBaoAuditNamespaceContents(native, network) {
		t.Fatal("an absent network denial was accepted")
	}
	for _, unexpected := range []namespaceinventory.Binding{
		{Name: "password", Namespace: ns, UID: "secret-uid", Kind: "Secret", Resource: "secrets"},
		{Name: "verify", Namespace: ns, UID: "pod-uid", Kind: "Pod", Resource: "pods"},
		{Name: "custom", Namespace: ns, UID: "account-uid", Kind: "ServiceAccount", Resource: "serviceaccounts"},
		{Name: "default", Namespace: "another-namespace", UID: "foreign-uid", Kind: "ServiceAccount", Resource: "serviceaccounts"},
		{Name: ns, Namespace: ns, UID: "replacement-uid", Kind: owned.Kind, Resource: owned.Resource},
		{Name: "allow-custom", Namespace: ns, UID: "foreign-policy-uid", Kind: owned.Kind, Resource: owned.Resource},
		{Name: "default-deny", Namespace: ns, UID: "wrong-api-uid", Kind: "NetworkPolicy", Resource: owned.Resource},
	} {
		if knownOpenBaoAuditNamespaceContents([]namespaceinventory.Binding{owned, unexpected}, network) {
			t.Fatalf("an unexpected %s could be removed with the replay namespace", unexpected.Resource)
		}
	}
}

func TestAuditReplayDefaultRequiresExactGenerationAndNamespace(t *testing.T) {
	namespace := benchmarkResource{Name: "openbao-audit-restore-71234567890", UID: "bfe65e3b-0998-44f5-9167-b0a2acabf049"}
	item := namespaceinventory.Binding{Name: "allow-dns", Namespace: namespace.Name, UID: "a1cdecee-60de-4bdb-a2d9-84df73fa1561",
		Kind: "CiliumNetworkPolicy", Resource: "ciliumnetworkpolicies.cilium.io"}
	expected, known := openBaoAuditNamespaceDefaultFor(item)
	if !known {
		t.Fatal("the generated DNS policy must be recognized")
	}
	labels := object{"app.kubernetes.io/managed-by": "kyverno", "generate.kyverno.io/policy-name": "add-default-deny",
		"generate.kyverno.io/rule-name": "generate-allow-dns", "generate.kyverno.io/trigger-uid": namespace.UID,
		"generate.kyverno.io/trigger-kind": "Namespace", "generate.kyverno.io/trigger-version": "v1",
		"generate.kyverno.io/policy-namespace": "", "generate.kyverno.io/trigger-group": "", "generate.kyverno.io/trigger-namespace": ""}
	current := object{"apiVersion": "cilium.io/v2", "kind": item.Kind, "metadata": object{
		"name": item.Name, "namespace": item.Namespace, "uid": item.UID, "resourceVersion": "42", "labels": labels,
	}}
	if !expected.matches(current, item, namespace) {
		t.Fatal("the observed production generation identity was refused")
	}
	for key, wrong := range map[string]string{
		"generate.kyverno.io/trigger-uid": "another-namespace",
		"generate.kyverno.io/policy-name": "another-policy",
		"generate.kyverno.io/rule-name":   "generate-default-deny",
		"app.kubernetes.io/managed-by":    "manually-created",
	} {
		original := labels[key]
		labels[key] = wrong
		if expected.matches(current, item, namespace) {
			t.Fatalf("the replaced policy was accepted with label %s=%s", key, wrong)
		}
		labels[key] = original
	}
	valueObject(current, "metadata")["uid"] = "51a67615-9991-48cb-9f4f-2ecd3f3bf95d"
	if expected.matches(current, item, namespace) {
		t.Fatal("the generated object was replaced after the inventory")
	}
}
