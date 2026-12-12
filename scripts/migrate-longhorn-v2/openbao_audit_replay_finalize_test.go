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
	} {
		if knownOpenBaoAuditNamespaceContents([]namespaceinventory.Binding{owned, unexpected}, network) {
			t.Fatalf("an unexpected %s could be removed with the replay namespace", unexpected.Resource)
		}
	}
}
