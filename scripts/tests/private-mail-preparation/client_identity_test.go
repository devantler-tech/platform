package preparation_test

import (
	"reflect"
	"testing"
)

func TestClientIdentityBundleReplacesUntrustedForwardingHeaders(t *testing.T) {
	objects := render(t, "k8s/bases/infrastructure/stalwart/client-identity/direct")
	route := object(t, objects, "HTTPRoute", "private-mail")
	annotations := mapping(t, mapping(t, route["metadata"])["annotations"])
	if annotations["external-dns.kubernetes.io/cloudflare-proxied"] != "false" {
		t.Fatal("the Email opt-in must select its directly reachable origin rather than a shared HTTP proxy")
	}
	rules := sequence(t, mapping(t, route["spec"])["rules"])
	if len(rules) != 3 || !reflect.DeepEqual(mapping(t, rules[2])["backendRefs"], signOnBackend) {
		t.Fatal("client identity must cover every rule that reaches the administration service")
	}
	for _, value := range rules[:2] {
		checkDirectClientIdentity(t, mapping(t, value))
	}
}

func checkDirectClientIdentity(t *testing.T, rule map[string]any) {
	t.Helper()
	filters := sequence(t, rule["filters"])
	if len(filters) != 2 {
		t.Fatal("expected the existing response policy and one client identity policy")
	}
	response := mapping(t, filters[0])
	if response["type"] != "ResponseHeaderModifier" {
		t.Fatal("client identity must preserve the existing response security policy")
	}
	// The same filter also carries the CORS headers for Bulwark's origin,
	// which TestAdministrationRouteAllowsOnlyBulwarkOrigin pins.
	responseSet := sequence(t, mapping(t, response["responseHeaderModifier"])["set"])
	if mapping(t, responseSet[0])["name"] != "Strict-Transport-Security" || mapping(t, responseSet[0])["value"] != "max-age=63072000; includeSubDomains; preload" {
		t.Fatal("client identity must preserve strict transport security")
	}
	filter := mapping(t, filters[1])
	if filter["type"] != "RequestHeaderModifier" {
		t.Fatal("the gateway must rewrite client identity")
	}
	headers := mapping(t, filter["requestHeaderModifier"])
	if headers["add"] != nil {
		t.Fatal("appending lets an earlier client header select the identity")
	}
	set := sequence(t, headers["set"])
	if len(set) != 1 || mapping(t, set[0])["name"] != "Forwarded" || mapping(t, set[0])["value"] != `for="%DOWNSTREAM_REMOTE_ADDRESS_WITHOUT_PORT%"` {
		t.Fatal("forwarding must replace the client value with connection metadata")
	}
	removed := map[any]bool{}
	for _, value := range sequence(t, headers["remove"]) {
		removed[value] = true
	}
	if !removed["X-Forwarded-For"] || !removed["X-Real-IP"] {
		t.Fatal("untrusted alternate client-address headers remain")
	}
	backends := sequence(t, rule["backendRefs"])
	if len(backends) != 1 || mapping(t, backends[0])["name"] != "private-mail" || mapping(t, backends[0])["port"] != 8080 {
		t.Fatal("client identity must retain the existing management backend")
	}
}

func TestProductionRouteCarriesGatewayClientIdentity(t *testing.T) {
	objects := render(t, productionInfrastructure)
	route := object(t, objects, "HTTPRoute", "private-mail")
	annotations := mapping(t, mapping(t, route["metadata"])["annotations"])
	if annotations["external-dns.kubernetes.io/cloudflare-proxied"] != "false" {
		t.Fatal("a proxied DNS record would hide the client address from the Gateway")
	}
	modifiers := 0
	for _, value := range sequence(t, mapping(t, route["spec"])["rules"]) {
		for _, filter := range sequence(t, mapping(t, value)["filters"]) {
			if mapping(t, filter)["type"] == "RequestHeaderModifier" {
				modifiers++
			}
		}
	}
	if modifiers != 2 {
		t.Fatalf("production must set the client address header once for each direct rule, got %d filters", modifiers)
	}
}
