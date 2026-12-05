package main

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestRestoredGuardSeparatesWebHookTLSFromProviderAuthority(t *testing.T) {
	const image = "ghcr.io/devantler-tech/business-site@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	run, namespace := fixturePairedRun, fixturePairedNamespace
	deployment := pairedFixtureGuardDeployment(run, namespace, image)
	pod := value(deployment, "spec", "template", "spec").(object)
	containers, _ := pod["containers"].([]any)
	if len(containers) != 2 || pod["automountServiceAccountToken"] != false || pod["hostNetwork"] == true {
		t.Fatal("expected precisely the private TLS edge and signed guard, with no cluster credentials")
	}
	edge, guard := containers[0].(object), containers[1].(object)
	mounts := func(container object) []any {
		volumes, _ := container["volumeMounts"].([]any)
		return volumes
	}
	if str(edge, "image") != pairedFixtureGatewayImage || !reflect.DeepEqual(mounts(edge), []any{
		object{"name": "serving", "mountPath": "/run/fixture-edge", "readOnly": true},
	}) || str(guard, "image") != image || !reflect.DeepEqual(mounts(guard), []any{
		object{"name": "reader", "mountPath": "/run/fixture-guard", "readOnly": true},
	}) {
		t.Fatal("the TLS key and signed reader authority were not projected separately")
	}
	if !reflect.DeepEqual(guard["args"], []any{"--customer-grant-guard-projection", "/run/fixture-guard/reader.json", "--listen", "127.0.0.1:8080"}) ||
		!reflect.DeepEqual(value(guard, "readinessProbe", "exec", "command"), []any{
			"/app/business-site", "--verify-customer-grant-guard-projection", "/run/fixture-guard/reader.json",
		}) {
		t.Fatal("the guard must serve on loopback and verify its registered authority before readiness")
	}
	f := newPairedReplayEvidenceFixture(t)
	secrets, err := pairedFixtureGuardTransportSecrets(f.proof.Binding)
	if err != nil {
		t.Fatal(err)
	}
	var envoy object
	if err := json.Unmarshal([]byte(decodedFixtureSecret(secrets[0], "envoy.json")), &envoy); err != nil {
		t.Fatal(err)
	}
	if envoy["admin"] != nil || envoy["dynamic_resources"] != nil {
		t.Fatal("the guard has an administrative or dynamic route")
	}
	listener := value(envoy, "static_resources", "listeners").([]any)[0].(object)
	chain := listener["filter_chains"].([]any)[0].(object)
	filter := chain["filters"].([]any)[0].(object)
	host := value(filter, "typed_config", "route_config", "virtual_hosts").([]any)[0].(object)
	routes := host["routes"].([]any)
	route := routes[0].(object)
	cluster := value(envoy, "static_resources", "clusters").([]any)[0].(object)
	endpoint := value(cluster, "load_assignment", "endpoints").([]any)[0].(object)["lb_endpoints"].([]any)[0].(object)
	if len(routes) != 1 || !reflect.DeepEqual(host["domains"], []any{"guard-restore." + namespace + ".svc.cluster.local"}) ||
		value(listener, "address", "socket_address", "port_value") != float64(8443) ||
		str(route, "match", "path") != "/check" || !reflect.DeepEqual(value(route, "match", "headers"), []any{
		object{"name": ":method", "string_match": object{"exact": "POST"}},
	}) || cluster["type"] != "STATIC" || str(endpoint, "endpoint", "address", "socket_address", "address") != "127.0.0.1" {
		t.Fatal("the guard edge must serve only the callback and forward to the loopback guard")
	}
}

func TestRestoredGuardOnlyExchangesTrafficWithItsHeldProvider(t *testing.T) {
	policies := pairedFixtureGuardPolicies(fixturePairedRun, fixturePairedNamespace)
	provider := object{ownerKey: fixturePairedRun, "app.kubernetes.io/component": "customer-identity"}
	guard := object{ownerKey: fixturePairedRun, "app.kubernetes.io/component": "guard-restore"}
	for index, want := range []struct {
		selector, peer  object
		direction, verb string
	}{
		{guard, provider, "egress", "toEndpoints"},
		{guard, provider, "ingress", "fromEndpoints"},
		{provider, guard, "ingress", "fromEndpoints"},
	} {
		policy := policies[index]
		rules := value(policy, "spec", want.direction).([]any)
		expected := []any{object{want.verb: []any{object{"matchLabels": want.peer}}, "toPorts": pairedTCPPorts(8443)}}
		if index == 0 {
			expected = append(expected, pairedDNSRule("accounts-restore."+fixturePairedNamespace+".svc.cluster.local"))
		}
		if !reflect.DeepEqual(value(policy, "spec", "endpointSelector", "matchLabels"), want.selector) ||
			!reflect.DeepEqual(rules, expected) || str(policy, "metadata", "namespace") != fixturePairedNamespace {
			t.Fatalf("unexpected protected connectivity for policy %d", index)
		}
	}
}
