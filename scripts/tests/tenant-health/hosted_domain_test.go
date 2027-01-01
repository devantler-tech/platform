package tenanthealth_test

import "testing"

func TestOnlyHostedDomainsCanWaitForCustomerDNS(t *testing.T) {
	stage := tenantStage(t, "apps")
	if stage["wait"] != true || stage["prune"] != true {
		t.Fatal("apps must still wait on platform workloads and prune removed projects")
	}
	seen := map[string]bool{}
	for _, obj := range render(t, "scripts/tests/hosted-domain/corner-bakery") {
		kind := obj["kind"].(string)
		switch kind {
		case "Certificate", "Issuer", "ListenerSet":
		default:
			continue
		}
		seen[kind] = true
		check := func(name, want string) {
			t.Helper()
			if got := healthOf(t, stage, group(obj["apiVersion"]), kind, obj); got != want {
				t.Errorf("%s %s: got %s, want %s", kind, name, got, want)
			}
		}
		check("as created", "Current")
		condition := map[string]any{"type": "Ready", "status": "False"}
		if kind == "ListenerSet" {
			condition["type"] = "Programmed"
		}
		obj["status"] = map[string]any{"conditions": []any{condition}}
		check("still waiting", "Current")
		metadata := obj["metadata"].(map[string]any)
		metadata["namespace"] = "unrelated"
		check("same label in another namespace", "InProgress")
		delete(metadata, "labels")
		check("unlabelled", "InProgress")
		condition["status"] = "True"
		check("unlabelled and ready", "Current")
	}
	for _, kind := range []string{"Certificate", "Issuer", "ListenerSet"} {
		if !seen[kind] {
			t.Errorf("missing %s from fixture", kind)
		}
	}
}
