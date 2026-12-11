package main

// cspell:words automount devantler serviceaccount

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

func TestRestoredSignInPlanGrantsOnlyTheThreeFixtureListeners(t *testing.T) {
	plan := restoredFixtureSignInPlan("5678", "verified-fixture-receipt")
	namespace := "portal-recovery-5678"
	probe := object{
		"platform.devantler.tech/restore-proof-run": "5678",
		"app.kubernetes.io/component":               "fixture-sign-in-probe",
		"io.cilium.k8s.policy.serviceaccount":       "fixture-sign-in-probe",
	}
	if name := str(plan.ServiceAccount, "metadata", "name"); name != "fixture-sign-in-probe" ||
		str(plan.ServiceAccount, "kind") != "ServiceAccount" || str(plan.ServiceAccount, "metadata", "namespace") != namespace ||
		plan.ServiceAccount["automountServiceAccountToken"] != false || plan.ServiceAccount["secrets"] != nil {
		t.Fatal("the sign-in probe received a token or a foreign service identity")
	}
	if plan.Receipt != "verified-fixture-receipt" || len(plan.Policies) != 4 {
		t.Fatal("the sign-in probe lost its receipt or exact policy set")
	}
	egress := plan.Policies[0]
	rules, _ := value(egress, "spec", "egress").([]any)
	if len(rules) != 3 || !reflect.DeepEqual(value(egress, "spec", "endpointSelector", "matchLabels"), probe) ||
		len(egress["spec"].(object)) != 3 ||
		!reflect.DeepEqual(value(egress, "spec", "egressDeny"), pairedGeneratedCiliumSpecs()["allow-dns"]["egress"]) {
		t.Fatal("the probe received unplanned egress or an unscoped selector")
	}
	for i, listener := range []struct {
		phase, component, port string
	}{
		{phase: "gateway", component: "fixture-portal-gateway", port: "8443"},
		{phase: "broker", component: "fixture-dex", port: "5556"},
		{phase: "identity", component: "customer-identity", port: "8443"},
	} {
		target := object{"platform.devantler.tech/restore-proof-run": "5678", "app.kubernetes.io/component": listener.component}
		sameNamespaceTarget := object{"platform.devantler.tech/restore-proof-run": "5678", "app.kubernetes.io/component": listener.component, "k8s:io.kubernetes.pod.namespace": namespace}
		sameNamespaceProbe := object{
			"platform.devantler.tech/restore-proof-run": "5678", "app.kubernetes.io/component": "fixture-sign-in-probe",
			"io.cilium.k8s.policy.serviceaccount": "fixture-sign-in-probe", "k8s:io.kubernetes.pod.namespace": namespace,
		}
		ports := []any{object{"ports": []any{object{"port": listener.port, "protocol": "TCP"}}}}
		wantEgress := object{"toEndpoints": []any{object{"matchLabels": sameNamespaceTarget}}, "toPorts": ports}
		if !reflect.DeepEqual(rules[i], wantEgress) {
			t.Fatalf("the %s egress rule reached outside its listener", listener.phase)
		}
		policy := plan.Policies[i+1]
		wantIngress := []any{object{"fromEndpoints": []any{object{"matchLabels": sameNamespaceProbe}}, "toPorts": ports}}
		if str(policy, "metadata", "name") != "fixture-sign-in-"+listener.phase ||
			!reflect.DeepEqual(value(policy, "spec", "endpointSelector", "matchLabels"), target) ||
			!reflect.DeepEqual(value(policy, "spec", "ingress"), wantIngress) || len(policy["spec"].(object)) != 2 {
			t.Fatalf("the %s ingress rule admitted a probe outside its service identity", listener.phase)
		}
	}
	for _, policy := range plan.Policies {
		if str(policy, "apiVersion") != "cilium.io/v2" || str(policy, "kind") != "CiliumNetworkPolicy" ||
			str(policy, "metadata", "namespace") != namespace || str(policy, "metadata", "labels", ownerKey) != "5678" {
			t.Fatal("a sign-in policy escaped the disposable restore")
		}
	}
}

func TestRestoredSignInPlanRequiresBoundPostReplayEvidence(t *testing.T) {
	k := refusedFixtureKubernetesClient(t)
	plan, err := k.planRestoredFixtureSignIn(fixturePairedRun, strings.Repeat("a", 40), "amd64", pairedFixturePostReplayEntryInput{}, nil)
	if err == nil || plan.Receipt != "" || plan.ServiceAccount != nil || plan.Probe != nil || len(plan.Policies) != 0 {
		t.Fatal("unbound replay input produced a sign-in plan")
	}
}

func refusedFixtureKubernetesClient(t *testing.T) client {
	t.Helper()
	return client{ctx: t.Context(), command: func(_ context.Context, args []string, _ []byte) ([]byte, error) {
		t.Fatalf("unbound proof reached Kubernetes: %q", args)
		return nil, errRefused
	}}
}
