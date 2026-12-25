package bulwark_test

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

const mailNamespace = "private-mail"

// mailPageHosts are the names that answer the mail server's web pages: its
// hostname under its Flux variable and as it is in production, and the wildcards
// that cover it.
var mailPageHosts = map[string]bool{
	"stalwart.${domain}": true, "stalwart.platform.devantler.tech": true,
	"*.${domain}": true, "*.platform.devantler.tech": true, "*.devantler.tech": true,
}

// The mail server's web pages have one route, whose paths
// scripts/tests/private-mail-preparation pins. Nothing else answers their host,
// and nothing else but the two discovery documents leads to the server.
func TestMailPagesHaveOneRoute(t *testing.T) {
	onlyRouteAnswering(t, mailPageHosts, mailNamespace, "private-mail")
	for _, item := range production(t) {
		kind, _ := item["kind"].(string)
		metadata, _ := item["metadata"].(map[string]any)
		if !strings.HasSuffix(kind, "Route") && kind != "Ingress" {
			continue
		}
		name, _ := metadata["name"].(string)
		if metadata["namespace"] == mailNamespace {
			if kind != "HTTPRoute" || (name != "private-mail" && name != "autoconfig" && name != "mta-sts") {
				t.Fatalf("%s %s is not one of the mail server's reviewed routes", kind, name)
			}
			continue
		}
		encoded, err := json.Marshal(item["spec"])
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(encoded), `"namespace":"private-mail"`) {
			t.Fatalf("%s %v/%s leads to the mail server's namespace", kind, metadata["namespace"], name)
		}
	}
}

// The sign-on chain in front of the mail server's pages: the route may name
// oauth2-proxy, the auth-proxy forwards the pages to the mail server and nothing
// else leads there, and its network policy reaches that one port.
func TestMailPagesSitBehindTheSSOChain(t *testing.T) {
	objects := production(t)
	granted := 0
	for _, entry := range sequence(t, mapping(t, objectIn(t, objects, "ReferenceGrant", ssoNamespace, "allow-mail-browser-backends")["spec"])["from"]) {
		if reflect.DeepEqual(entry, map[string]any{"group": "gateway.networking.k8s.io", "kind": "HTTPRoute", "namespace": mailNamespace}) {
			granted++
		}
	}
	if granted != 1 {
		t.Fatalf("oauth2-proxy's ReferenceGrant must admit the mail server's route exactly once, got %d", granted)
	}

	_, dynamic, _ := authProxyConfig(t, objects)
	root := mapping(t, dynamic["http"])
	services := mapping(t, root["services"])
	if !reflect.DeepEqual(mapping(t, services["private-mail"]), map[string]any{"loadBalancer": map[string]any{
		"servers": []any{map[string]any{"url": "http://private-mail.private-mail.svc.cluster.local:8080"}},
	}}) {
		t.Fatalf("the auth-proxy must forward only to the mail server's Service, got %v", services["private-mail"])
	}
	for name, service := range services {
		encoded, err := json.Marshal(service)
		if err != nil {
			t.Fatal(err)
		}
		if name != "private-mail" && strings.Contains(string(encoded), mailNamespace) {
			t.Fatalf("the auth-proxy's service %q also leads to the mail server", name)
		}
	}
	for name, entry := range mapping(t, root["routers"]) {
		router := mapping(t, entry)
		rule, _ := router["rule"].(string)
		if name == "stalwart" {
			continue
		}
		if router["service"] == "private-mail" {
			t.Fatalf("the auth-proxy's router %q also leads to the mail server", name)
		}
		if parsed, err := parser.ParseExpr(rule); err != nil || !servesOtherHosts(parsed, mailPageHosts) {
			t.Fatalf("the auth-proxy's router %q may answer the mail server's host, because its rule does not limit it to other hosts: %s", name, rule)
		}
	}

	wantEgress := map[string]any{
		"toEndpoints": []any{map[string]any{"matchLabels": map[string]any{"k8s:io.kubernetes.pod.namespace": mailNamespace, "app": "private-mail"}}},
		"toPorts":     []any{map[string]any{"ports": []any{map[string]any{"port": "8081", "protocol": "TCP"}}}},
	}
	found := 0
	for _, rule := range sequence(t, mapping(t, objectIn(t, objects, "CiliumNetworkPolicy", ssoNamespace, "allow-auth-proxy")["spec"])["egress"]) {
		if reflect.DeepEqual(rule, wantEgress) {
			found++
			continue
		}
		encoded, err := json.Marshal(rule)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(encoded), mailNamespace) {
			t.Fatalf("the auth-proxy has another egress rule to the mail server's namespace: %s", encoded)
		}
	}
	if found != 1 {
		t.Fatalf("the auth-proxy must have exactly one egress rule to the mail server's client proxy on 8081, got %d", found)
	}
}

// The auth-proxy forwards the mail server's pages and no other path. The server
// limits and bans by client address, so a path that is not one of its pages must
// stop here.
func TestAuthProxyForwardsOnlyTheMailServersPages(t *testing.T) {
	_, dynamic, _ := authProxyConfig(t, production(t))
	router := mapping(t, mapping(t, mapping(t, dynamic["http"])["routers"])["stalwart"])
	rule, _ := router["rule"].(string)
	if !reflect.DeepEqual(router, map[string]any{"rule": rule, "entryPoints": []any{"web", "mail"}, "middlewares": []any{"mail-forwarded-headers"}, "service": "private-mail"}) {
		t.Fatalf("the router must only match, clean the forwarding headers and forward, got %v", router)
	}
	// Traefik reads a rule as a Go expression, and its pattern as a Go one.
	parsed, err := parser.ParseExpr(rule)
	if err != nil {
		t.Fatal(err)
	}
	both, _ := parsed.(*ast.BinaryExpr)
	if both == nil {
		t.Fatalf("the rule must be the host and one path pattern, got %s", rule)
	}
	argument := func(part ast.Expr, matcher string) string {
		call, _ := part.(*ast.CallExpr)
		if call == nil || len(call.Args) != 1 {
			t.Fatalf("the rule must be the host and one path pattern, got %s", rule)
		}
		name, _ := call.Fun.(*ast.Ident)
		value, _ := call.Args[0].(*ast.BasicLit)
		if name == nil || name.Name != matcher || value == nil {
			t.Fatalf("the rule must be the host and one path pattern, got %s", rule)
		}
		text, err := strconv.Unquote(value.Value)
		if err != nil {
			t.Fatal(err)
		}
		return text
	}
	if both.Op.String() != "&&" || argument(both.X, "Host") != "stalwart.${domain}" {
		t.Fatalf("the rule must be limited to the mail server's host, got %s", rule)
	}
	pattern, err := regexp.Compile(argument(both.Y, "PathRegexp"))
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]bool{
		"/": true, "/login": true, "/device/": true, "/account": true, "/account/oauth/callback": true,
		"/admin/": true, "/admin/assets/index.js": true, "/api/auth": true, "/api/discover/a@example.test": true,
		"/ui-0123456789abcdef.css": true, "/ui-0123456789abcdef.js": true, "/ui-0.css": true, "/auth/logout": true,
		"/accounts": false, "/administrator": false, "/apis": false, "/loginx": false, "//": false, "/x/login": false,
		"/jmap/session": false, "/dav/cal": false, "/auth/token": false, "/auth/device": false, "/metrics/prometheus": false,
		"/.well-known/jmap": false, "/healthz/ready": false, "/Login": false, "/index.html": false,
		"/ui-ABCDEF.css": false, "/ui-ab.CSS": false, "/UI-ab.css": false, "/ui-ab.html": false, "/ui-ab.js.map": false, "/ui-ab.json": false,
		"/ui-ab.php": false, "/ui-ab": false, "/ui-ab.": false, "/ui-abXcss": false, "/ui-.css": false, "/ui.css": false, "/uiab.css": false, "/ui-ag.css": false,
		"/ui-ab.css/": false, "/ui-ab.css/x": false, "/ui-ab.cssx": false, "/ui-ab/x.css": false, "/ui-ab.css.css": false, "/x/ui-ab.css": false,
		"/auth": false, "/auth/": false, "/auth/logoutx": false, "/auth/logout/": false, "/auth/logout/x": false, "/auth/Logout": false,
		"/auth/register": false, "/x/auth/logout": false, "/logout": false,
	} {
		if pattern.MatchString(path) != want {
			t.Errorf("the auth-proxy's answer for %s must be %v", path, want)
		}
	}
}
