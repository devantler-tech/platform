package preparation_test

import (
	"os"
	"reflect"
	"strings"
	"testing"
)

// clientAddressFilter is what every route to the mail server's client proxy must
// carry: the Gateway writes the client address, and nothing the client sent in
// its place survives. Without it a request is answered 400, or
// reaches the server as an address the client chose. X-Forwarded-For stays for a
// client proxy that still reads it during a rollout.
var clientAddressFilter = map[string]any{
	"type": "RequestHeaderModifier",
	"requestHeaderModifier": map[string]any{
		"set": []any{
			map[string]any{"name": "X-Mail-Client-Address", "value": "%DOWNSTREAM_REMOTE_ADDRESS_WITHOUT_PORT%"},
			map[string]any{"name": "X-Forwarded-For", "value": "%DOWNSTREAM_REMOTE_ADDRESS_WITHOUT_PORT%"},
		},
		"remove": []any{"Forwarded", "X-Real-IP"},
	},
}

func renderProductionMailInfrastructure(t *testing.T) []map[string]any {
	t.Helper()
	return append(render(t, "k8s/providers/hetzner/infrastructure"), render(t, productionInfrastructure)...)
}

// Every route to the mail server's client proxy must set the client address
// itself, whichever names and paths it serves and however many backends a rule
// has. A rule without a backend, such as a redirect, does not reach the proxy.
// The rule for the web pages reaches it through the GitHub sign-on, which passes
// the address on. Without it, everyone on those pages would share one address,
// and one person's failed sign-ins would shut out the rest.
func TestEveryMailRouteSetsTheClientAddress(t *testing.T) {
	seen := map[string]bool{}
	routes := append(renderProductionMailInfrastructure(t), render(t, "k8s/providers/hetzner/apps")...)
	for _, item := range routes {
		metadata, _ := item["metadata"].(map[string]any)
		if item["kind"] != "HTTPRoute" {
			continue
		}
		namespace, _ := metadata["namespace"].(string)
		for _, value := range sequence(t, mapping(t, item["spec"])["rules"]) {
			rule := mapping(t, value)
			reaches := false
			backends, _ := rule["backendRefs"].([]any)
			for _, backend := range backends {
				ref := mapping(t, backend)
				target, _ := ref["namespace"].(string)
				if target == "" {
					target = namespace
				}
				reaches = reaches || (ref["name"] == "private-mail" && target == "private-mail") ||
					(ref["name"] == "oauth2-proxy-mail" && namespace == "private-mail")
			}
			if !reaches {
				continue
			}
			name, _ := metadata["name"].(string)
			seen[name] = true
			filters, _ := rule["filters"].([]any)
			found := false
			for _, filter := range filters {
				found = found || reflect.DeepEqual(filter, clientAddressFilter)
			}
			if !found {
				t.Fatalf("HTTPRoute %s/%s must replace the client address the client sent on every rule that reaches the proxy", namespace, name)
			}
		}
	}
	for _, name := range []string{"private-mail", "autoconfig", "mta-sts"} {
		if !seen[name] {
			t.Fatalf("the %s route was not checked, so nothing proves it sets the client address", name)
		}
	}
}

// The names mail software looks up on the domain (#6662). Each serves one document
// the mail server already produces, by GET, on an exact path: nothing else of
// Stalwart's web side, sign-in and administration included, is reachable on them.
// Both stay DNS-only, like every company Email host.
func TestMailDiscoveryServesOnlyItsDocuments(t *testing.T) {
	objects := render(t, productionInfrastructure)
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
// unreadable to the Gateway. They admit routes from the mail namespace only, so no
// other namespace can answer these names on the trusted certificate.
func TestMailDiscoveryCertificateIsTheOnlyOneTheGatewayReads(t *testing.T) {
	infrastructure := renderProductionMailInfrastructure(t)
	certificate := mapping(t, object(t, infrastructure, "Certificate", "mail-discovery")["spec"])
	if certificate["secretName"] != "mail-discovery-tls" || !reflect.DeepEqual(certificate["dnsNames"], []any{"autoconfig.devantler.tech", "mta-sts.devantler.tech"}) {
		t.Fatalf("the discovery certificate must cover exactly the two names, got %v", certificate["dnsNames"])
	}
	grant := mapping(t, object(t, infrastructure, "ReferenceGrant", "platform-gateway-mail-discovery-tls")["spec"])
	wantGrant := map[string]any{
		"from": []any{map[string]any{"group": "gateway.networking.k8s.io", "kind": "Gateway", "namespace": "kube-system"}},
		"to":   []any{map[string]any{"group": "", "kind": "Secret", "name": "mail-discovery-tls"}},
	}
	if !reflect.DeepEqual(grant, wantGrant) {
		t.Fatalf("the Gateway may read the discovery Secret only, got %v", grant)
	}
	for _, item := range append(infrastructure, render(t, "k8s/providers/hetzner/apps")...) {
		metadata, _ := item["metadata"].(map[string]any)
		if item["kind"] != "ReferenceGrant" || metadata["namespace"] != "private-mail" || metadata["name"] == "platform-gateway-mail-discovery-tls" {
			continue
		}
		t.Fatalf("ReferenceGrant %s: no other Secret in the mail namespace may be read across namespaces", metadata["name"])
	}

	gateway := mapping(t, object(t, infrastructure, "Gateway", "platform")["spec"])
	found := map[string]bool{}
	for _, item := range sequence(t, gateway["listeners"]) {
		listener := mapping(t, item)
		name, _ := listener["name"].(string)
		hostname, _ := listener["hostname"].(string)
		if !strings.HasPrefix(hostname, "autoconfig.") && !strings.HasPrefix(hostname, "mta-sts.") {
			continue
		}
		found[hostname] = true
		wantTLS := map[string]any{
			"mode":            "Terminate",
			"certificateRefs": []any{map[string]any{"kind": "Secret", "group": "", "namespace": "private-mail", "name": "mail-discovery-tls"}},
		}
		wantRoutes := map[string]any{
			"namespaces": map[string]any{"from": "Selector", "selector": map[string]any{"matchLabels": map[string]any{"kubernetes.io/metadata.name": "private-mail"}}},
			"kinds":      []any{map[string]any{"group": "gateway.networking.k8s.io", "kind": "HTTPRoute"}},
		}
		if listener["protocol"] != "HTTPS" || listener["port"] != 443 || !reflect.DeepEqual(listener["tls"], wantTLS) || !reflect.DeepEqual(listener["allowedRoutes"], wantRoutes) {
			t.Fatalf("listener %s must terminate TLS for %s with the discovery certificate and admit HTTPRoutes from the mail namespace only", name, hostname)
		}
		if name != "https-"+strings.ReplaceAll(hostname, ".", "-") {
			t.Fatalf("listener %s must be named after its hostname %s, so the routes find it", name, hostname)
		}
	}
	if len(found) != 2 {
		t.Fatalf("both names need a listener of their own, got %v", found)
	}
}

// Senders use the DNS id to decide when to fetch the policy again. Keep the
// existing id while deploying the HTTPS policy. Publish a new id after public
// readback confirms the new policy, so senders cannot cache the old body with
// the new id.
func TestTheMTASTSRecordBelongsToTheDeclaredPolicy(t *testing.T) {
	const (
		id          = "2026121201"
		policy      = `update("MtaSts", map[string]any{"mode": mtaStsMode, "maxAge": 7 * day, "mxHosts": map[string]bool{v.Hostname: true}}),`
		host        = "--hostname=mail.devantler.tech"
		enforceFlag = "--mta-sts-enforce"
		enforcing   = true
	)
	infrastructure := renderProductionMailInfrastructure(t)
	want := []any{map[string]any{
		"dnsName":    "_mta-sts.devantler.tech",
		"recordTTL":  300,
		"recordType": "TXT",
		"targets":    []any{"v=STSv1; id=" + id},
		"providerSpecific": []any{
			map[string]any{"name": "cloudflare/proxied", "value": "false"},
		},
	}}
	if endpoints := mapping(t, object(t, infrastructure, "DNSEndpoint", "mail-discovery")["spec"])["endpoints"]; !reflect.DeepEqual(endpoints, want) {
		t.Fatalf("the MTA-STS record must be exactly the reviewed one, got %v", endpoints)
	}
	records := 0
	for _, item := range append(infrastructure, render(t, "k8s/providers/hetzner/apps")...) {
		if item["kind"] != "DNSEndpoint" {
			continue
		}
		endpoints, _ := mapping(t, item["spec"])["endpoints"].([]any)
		for _, value := range endpoints {
			if name, _ := mapping(t, value)["dnsName"].(string); strings.HasPrefix(name, "_mta-sts.") {
				records++
			}
		}
	}
	if records != 1 {
		t.Fatalf("exactly one MTA-STS record may exist, got %d", records)
	}

	const rule = "verify the intended HTTPS policy before publishing a new DNS id"
	plan, err := os.ReadFile("../../private-mail-config/config.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(plan), `update("MtaSts"`) != 1 || strings.Count(string(plan), policy) != 1 {
		t.Fatalf("the declared MTA-STS policy changed: %s", rule)
	}
	pod := mapping(t, mapping(t, mapping(t, object(t, infrastructure, "StatefulSet", "private-mail")["spec"])["template"])["spec"])
	named := 0
	enforcementFlags := 0
	for _, value := range sequence(t, pod["initContainers"]) {
		container := mapping(t, value)
		if container["name"] != "configure" {
			continue
		}
		for _, raw := range sequence(t, container["args"]) {
			arg := raw.(string)
			if arg == host {
				named++
			}
			name, _, _ := strings.Cut(strings.TrimLeft(arg, "-"), "=")
			if name == "mta-sts-enforce" {
				if arg != enforceFlag {
					t.Fatalf("use %s to select enforcement, got %s", enforceFlag, arg)
				}
				enforcementFlags++
			}
		}
	}
	if named != 1 {
		t.Fatalf("the host the MTA-STS policy names changed: %s", rule)
	}
	if enforcementFlags > 1 || (enforcementFlags == 1) != enforcing {
		t.Fatalf("the MTA-STS mode changed: %s", rule)
	}
}

func TestTLSReportsGoToTheApprovedAddress(t *testing.T) {
	const recordName = "_smtp._tls.devantler.tech"
	infrastructure := renderProductionMailInfrastructure(t)
	reporting := object(t, infrastructure, "DNSEndpoint", "mail-tls-reports")
	if namespace := mapping(t, reporting["metadata"])["namespace"]; namespace != "private-mail" {
		t.Fatalf("TLS reporting must be owned by private-mail, got %v", namespace)
	}
	want := []any{map[string]any{
		"dnsName":    recordName,
		"recordTTL":  300,
		"recordType": "TXT",
		"targets":    []any{"v=TLSRPTv1;rua=mailto:postmaster@devantler.tech"},
		"providerSpecific": []any{
			map[string]any{"name": "cloudflare/proxied", "value": "false"},
		},
	}}
	if endpoints := mapping(t, reporting["spec"])["endpoints"]; !reflect.DeepEqual(endpoints, want) {
		t.Fatalf("TLS reporting record must use the approved address, got %v", endpoints)
	}
	records := 0
	for _, item := range append(infrastructure, render(t, "k8s/providers/hetzner/apps")...) {
		if item["kind"] != "DNSEndpoint" {
			continue
		}
		for _, endpoint := range sequence(t, mapping(t, item["spec"])["endpoints"]) {
			if mapping(t, endpoint)["dnsName"] == recordName {
				records++
			}
		}
	}
	if records != 1 {
		t.Fatalf("exactly one TLS reporting record may exist, got %d", records)
	}
}
