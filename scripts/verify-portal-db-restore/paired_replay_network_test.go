package main

import (
	"reflect"
	"strings"
	"testing"
)

func TestPairedReplayNetworkGrantsOnlyTheRequiredPrivateConnections(t *testing.T) {
	const run = "1234"
	const ns = "portal-recovery-1234"
	const account = "0123456789abcdef0123456789abcdef"
	const journal = account + ".eu.r2.cloudflarestorage.com"
	plan, err := pairedReplayNetworkPlan(run, account)
	if err != nil {
		t.Fatal(err)
	}
	items, ok := plan["items"].([]object)
	if !ok || len(items) != 3 {
		t.Fatal("expected only replay egress and ingress on its two held services")
	}
	for _, policy := range items {
		if str(policy, "apiVersion") != "cilium.io/v2" || str(policy, "kind") != "CiliumNetworkPolicy" ||
			str(policy, "metadata", "namespace") != ns || str(policy, "metadata", "labels", ownerKey) != run {
			t.Fatal("replay connectivity escaped the held run")
		}
	}
	const namespaceLabel = "k8s:io.kubernetes.pod.namespace"
	replay := object{ownerKey: run, "app.kubernetes.io/component": "customer-removal-replay", "io.cilium.k8s.policy.serviceaccount": "removal-replay"}
	portal := object{ownerKey: run, "cnpg.io/cluster": "portal-restore", "cnpg.io/instanceRole": "primary"}
	identity := object{ownerKey: run, "app.kubernetes.io/component": "customer-identity"}
	if !reflect.DeepEqual(value(items[0], "spec", "endpointSelector", "matchLabels"), replay) {
		t.Fatal("replay egress is not restricted to the replay workload")
	}
	actual := value(items[0], "spec", "egress").([]any)
	next := func(labels object, port string) object {
		return object{"toEndpoints": []any{object{"matchLabels": labels}},
			"toPorts": []any{object{"ports": []any{object{"port": port, "protocol": "TCP"}}}}}
	}
	want := []any{
		object{"toEntities": []any{"kube-apiserver"}},
		next(portal, "5432"),
		next(identity, "8443"),
		object{"toFQDNs": []any{object{"matchName": journal}},
			"toPorts": []any{object{"ports": []any{object{"port": "443", "protocol": "TCP"}}}}},
		object{"toEndpoints": []any{object{"matchLabels": object{namespaceLabel: "kube-system", "k8s-app": "kube-dns"}}},
			"toPorts": []any{object{
				"ports": []any{object{"port": "53", "protocol": "UDP"}, object{"port": "53", "protocol": "TCP"}},
				"rules": object{"dns": []any{
					object{"matchName": "portal-restore-rw." + ns + ".svc.cluster.local"},
					object{"matchName": "accounts-restore." + ns + ".svc.cluster.local"},
					object{"matchName": journal},
				}},
			}},
		},
	}
	if !reflect.DeepEqual(actual, want) || value(items[0], "spec", "ingress") != nil {
		t.Fatal("the replay job can reach something other than its API, restored pair or EU journal")
	}
	for i, entry := range []struct {
		selector object
		port     string
	}{{portal, "5432"}, {identity, "8443"}} {
		policy := items[i+1]
		ingress := []any{object{"fromEndpoints": []any{object{"matchLabels": replay}},
			"toPorts": []any{object{"ports": []any{object{"port": entry.port, "protocol": "TCP"}}}}}}
		if !reflect.DeepEqual(value(policy, "spec", "endpointSelector", "matchLabels"), entry.selector) ||
			!reflect.DeepEqual(value(policy, "spec", "ingress"), ingress) || value(policy, "spec", "egress") != nil {
			t.Fatal("a restored service admits traffic from outside its replay path")
		}
	}
}

func TestPairedReplayNetworkRefusesForeignScopeAndUntrustedJournal(t *testing.T) {
	for _, trial := range []struct{ run, journal string }{
		{"../business-site", strings.Repeat("a", 32)},
		{"1234", "https://example.invalid"},
		{"1234", strings.Repeat("a", 32) + ".r2.cloudflarestorage.com"},
		{"1234", strings.Repeat("g", 32)},
	} {
		if plan, err := pairedReplayNetworkPlan(trial.run, trial.journal); plan != nil || err == nil {
			t.Fatal("unexpected run or journal gained replay connectivity")
		}
	}
}
