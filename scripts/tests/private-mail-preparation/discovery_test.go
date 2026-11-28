package preparation_test

import (
	"reflect"
	"strings"
	"testing"
)

// clientAddressFilter is what every route to the mail server's client proxy must
// carry: the Gateway writes the client address, and nothing the client sent in
// its place survives. Without it a request with its own X-Forwarded-For is
// answered 400, or reaches the server as an address the client chose.
var clientAddressFilter = map[string]any{
	"type": "RequestHeaderModifier",
	"requestHeaderModifier": map[string]any{
		"set":    []any{map[string]any{"name": "X-Forwarded-For", "value": "%DOWNSTREAM_REMOTE_ADDRESS_WITHOUT_PORT%"}},
		"remove": []any{"Forwarded", "X-Real-IP"},
	},
}

// Every route to the mail server's client proxy must set the client address
// itself, whichever names and paths it serves.
func TestEveryMailRouteSetsTheClientAddress(t *testing.T) {
	routes := 0
	for _, item := range render(t, "k8s/providers/hetzner/apps") {
		metadata, _ := item["metadata"].(map[string]any)
		if item["kind"] != "HTTPRoute" || metadata["namespace"] != "private-mail" {
			continue
		}
		for _, rule := range sequence(t, mapping(t, item["spec"])["rules"]) {
			backends := sequence(t, mapping(t, rule)["backendRefs"])
			if backend := mapping(t, backends[0]); len(backends) != 1 || backend["name"] != "private-mail" {
				continue
			}
			routes++
			found := false
			for _, filter := range sequence(t, mapping(t, rule)["filters"]) {
				found = found || reflect.DeepEqual(filter, clientAddressFilter)
			}
			if !found {
				t.Fatalf("HTTPRoute %s must replace the client address the client sent", metadata["name"])
			}
		}
	}
	if routes < 3 {
		t.Fatalf("the mail route, autoconfig and mta-sts must all be checked, got %d", routes)
	}
}

// The names mail software looks up on the domain (#6662). Each serves one document
// the mail server already produces, by GET, on an exact path: nothing else of
// Stalwart's web side, sign-in and administration included, is reachable on them.
// Both stay DNS-only, like every company Email host.
func TestMailDiscoveryServesOnlyItsDocuments(t *testing.T) {
	objects := render(t, "k8s/providers/hetzner/apps")
	filters := []any{
		map[string]any{
			"type": "ResponseHeaderModifier",
			"responseHeaderModifier": map[string]any{"set": []any{
				map[string]any{"name": "Strict-Transport-Security", "value": "max-age=63072000; includeSubDomains; preload"},
			}},
		},
		clientAddressFilter,
	}
	get := func(path string) any {
		return map[string]any{"method": "GET", "path": map[string]any{"type": "Exact", "value": path}}
	}
	for name, want := range map[string]struct {
		hostname, listener string
		matches            []any
	}{
		"autoconfig": {"autoconfig.devantler.tech", "https-autoconfig-devantler-tech", []any{get("/mail/config-v1.1.xml"), get("/.well-known/autoconfig/mail/config-v1.1.xml")}},
		"mta-sts":    {"mta-sts.devantler.tech", "https-mta-sts-devantler-tech", []any{get("/.well-known/mta-sts.txt")}},
	} {
		route := object(t, objects, "HTTPRoute", name)
		metadata := mapping(t, route["metadata"])
		if metadata["namespace"] != "private-mail" || mapping(t, metadata["annotations"])["external-dns.kubernetes.io/cloudflare-proxied"] != "false" {
			t.Fatalf("%s must be a DNS-only route in the mail namespace", name)
		}
		spec := mapping(t, route["spec"])
		wantParents := []any{map[string]any{"name": "platform", "namespace": "kube-system", "sectionName": want.listener}}
		wantRules := []any{map[string]any{
			"matches":     want.matches,
			"filters":     filters,
			"backendRefs": []any{map[string]any{"name": "private-mail", "port": 8080}},
		}}
		if !reflect.DeepEqual(spec["hostnames"], []any{want.hostname}) || !reflect.DeepEqual(spec["parentRefs"], wantParents) {
			t.Fatalf("%s must answer only %s, on its own listener, got %v and %v", name, want.hostname, spec["hostnames"], spec["parentRefs"])
		}
		if !reflect.DeepEqual(spec["rules"], wantRules) {
			t.Fatalf("%s must serve exactly its documents by GET on exact paths, got %v", name, spec["rules"])
		}
	}
}

// The listeners present one certificate for the two names, read through a grant
// that names that Secret only: the mail server's own private-mail-tls stays
// unreadable to the Gateway.
func TestMailDiscoveryCertificateIsTheOnlyOneTheGatewayReads(t *testing.T) {
	apps := render(t, "k8s/providers/hetzner/apps")
	certificate := mapping(t, object(t, apps, "Certificate", "mail-discovery")["spec"])
	if certificate["secretName"] != "mail-discovery-tls" || !reflect.DeepEqual(certificate["dnsNames"], []any{"autoconfig.devantler.tech", "mta-sts.devantler.tech"}) {
		t.Fatalf("the discovery certificate must cover exactly the two names, got %v", certificate["dnsNames"])
	}
	grant := mapping(t, object(t, apps, "ReferenceGrant", "platform-gateway-mail-discovery-tls")["spec"])
	wantGrant := map[string]any{
		"from": []any{map[string]any{"group": "gateway.networking.k8s.io", "kind": "Gateway", "namespace": "kube-system"}},
		"to":   []any{map[string]any{"group": "", "kind": "Secret", "name": "mail-discovery-tls"}},
	}
	if !reflect.DeepEqual(grant, wantGrant) {
		t.Fatalf("the Gateway may read the discovery Secret only, got %v", grant)
	}
	for _, item := range apps {
		metadata, _ := item["metadata"].(map[string]any)
		if item["kind"] != "ReferenceGrant" || metadata["namespace"] != "private-mail" || metadata["name"] == "platform-gateway-mail-discovery-tls" {
			continue
		}
		t.Fatalf("ReferenceGrant %s: no other Secret in the mail namespace may be read across namespaces", metadata["name"])
	}

	gateway := mapping(t, object(t, render(t, "k8s/providers/hetzner/infrastructure"), "Gateway", "platform")["spec"])
	found := map[string]bool{}
	for _, item := range sequence(t, gateway["listeners"]) {
		listener := mapping(t, item)
		name, _ := listener["name"].(string)
		hostname, _ := listener["hostname"].(string)
		if !strings.HasPrefix(hostname, "autoconfig.") && !strings.HasPrefix(hostname, "mta-sts.") {
			continue
		}
		found[hostname] = true
		refs := mapping(t, listener["tls"])["certificateRefs"]
		want := []any{map[string]any{"kind": "Secret", "group": "", "namespace": "private-mail", "name": "mail-discovery-tls"}}
		kinds := mapping(t, listener["allowedRoutes"])["kinds"]
		if listener["protocol"] != "HTTPS" || listener["port"] != 443 || mapping(t, listener["tls"])["mode"] != "Terminate" || !reflect.DeepEqual(refs, want) ||
			!reflect.DeepEqual(kinds, []any{map[string]any{"group": "gateway.networking.k8s.io", "kind": "HTTPRoute"}}) {
			t.Fatalf("listener %s must terminate TLS for %s with the discovery certificate and admit HTTPRoutes only", name, hostname)
		}
		if name != "https-"+strings.ReplaceAll(hostname, ".", "-") {
			t.Fatalf("listener %s must be named after its hostname %s, so the routes find it", name, hostname)
		}
	}
	if len(found) != 2 {
		t.Fatalf("both names need a listener of their own, got %v", found)
	}
}

// Senders learn of the policy from this record, so it must name exactly one
// version and stay DNS-only. Its id changes with the policy the server serves.
func TestMTASTSMarkerIsPublished(t *testing.T) {
	endpoints := mapping(t, object(t, render(t, "k8s/providers/hetzner/apps"), "DNSEndpoint", "mail-discovery")["spec"])["endpoints"]
	want := []any{map[string]any{
		"dnsName":    "_mta-sts.devantler.tech",
		"recordTTL":  300,
		"recordType": "TXT",
		"targets":    []any{"v=STSv1; id=2026112801"},
		"providerSpecific": []any{
			map[string]any{"name": "cloudflare/proxied", "value": "false"},
		},
	}}
	if !reflect.DeepEqual(endpoints, want) {
		t.Fatalf("the MTA-STS marker must be exactly the reviewed record, got %v", endpoints)
	}
}
