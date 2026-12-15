package preparation_test

import "testing"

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
