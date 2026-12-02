package preparation_test

import (
	"fmt"
	"reflect"
	"slices"
	"testing"
)

// openPaths are the only paths of the mail server's web host that are reached
// without the GitHub sign-on, because mail apps and programs cannot sign in with
// GitHub. docs/operations/email-secure-defaults.md names the caller of each.
var openPaths = []any{
	openPath("PathPrefix", "/jmap"),
	openPath("PathPrefix", "/dav"),
	openPath("Exact", "/auth/token"),
	openPath("Exact", "/.well-known/jmap"),
	openPath("Exact", "/.well-known/caldav"),
	openPath("Exact", "/.well-known/carddav"),
	openPath("Exact", "/.well-known/oauth-authorization-server"),
	openPath("Exact", "/healthz/ready"),
}

func openPath(kind, value string) any {
	return map[string]any{"path": map[string]any{"type": kind, "value": value}}
}

var (
	mailServerBackend    = []any{map[string]any{"name": "private-mail", "port": 8080}}
	signOnBackend        = []any{map[string]any{"name": "oauth2-proxy", "namespace": "oauth2-proxy", "port": 80}}
	bulwarkOriginHeaders = []any{map[string]any{"name": "Origin", "value": "https://mail.${domain}"}}
)

// webPagesFault says how a route leaves a page of the mail server open, or
// nothing. Everything goes to the sign-on unless a match on the list says
// otherwise, so a rule that reaches the server may carry only those matches: a
// rule without any, a prefix such as "/" or a regular expression would let
// more through than it names. The exact Bulwark origin may narrow a match,
// but clients without an Origin header still need every listed path.
// A filter may only change headers: a rewrite could turn an open path into a page.
func webPagesFault(rules []any) string {
	open, signOn := map[string]bool{}, 0
	for _, item := range rules {
		rule, _ := item.(map[string]any)
		matches, _ := rule["matches"].([]any)
		filters, _ := rule["filters"].([]any)
		for _, value := range filters {
			filter, _ := value.(map[string]any)
			if filter["type"] != "RequestHeaderModifier" && filter["type"] != "ResponseHeaderModifier" {
				return fmt.Sprintf("a filter does more than change headers: %v", filter["type"])
			}
		}
		if reflect.DeepEqual(rule["backendRefs"], signOnBackend) {
			// Without a match the rule is the catch-all. With one, it could take a
			// mail app's path back behind the sign-on.
			if matches != nil {
				return "the sign-on rule is not the catch-all"
			}
			signOn++
			continue
		}
		if !reflect.DeepEqual(rule["backendRefs"], mailServerBackend) {
			return fmt.Sprintf("a rule leads to neither the sign-on nor the mail server alone: %v", rule["backendRefs"])
		}
		if len(matches) == 0 {
			return "the catch-all leads straight to the mail server"
		}
		for _, value := range matches {
			match, _ := value.(map[string]any)
			path, _ := match["path"].(map[string]any)
			pathOnly := map[string]any{"path": path}
			if !slices.ContainsFunc(openPaths, func(open any) bool { return reflect.DeepEqual(open, pathOnly) }) {
				return fmt.Sprintf("an open path is not on the list: %v", path)
			}
			switch {
			case reflect.DeepEqual(match, pathOnly):
				open[fmt.Sprint(path)] = true
			case !reflect.DeepEqual(match, map[string]any{"path": path, "headers": bulwarkOriginHeaders}):
				return fmt.Sprintf("unexpected conditions on an open path: %v", match)
			}
		}
	}
	if len(open) != len(openPaths) {
		return fmt.Sprintf("%d of the %d open paths are served", len(open), len(openPaths))
	}
	if signOn != 1 {
		return fmt.Sprintf("%d rules lead to the sign-on, want one", signOn)
	}
	return ""
}

// The mail server's sign-in, account and administration pages are reached only
// after the GitHub sign-on. Mail apps and programs go straight to the server on
// the listed paths, whichever bundle renders the route.
func TestWebPagesAreBehindTheSignOn(t *testing.T) {
	for _, path := range []string{
		"k8s/bases/infrastructure/stalwart/administration", "k8s/bases/infrastructure/stalwart/client-identity/direct",
		"k8s/bases/infrastructure/stalwart/client-identity/proxy", productionInfrastructure,
	} {
		spec := mapping(t, object(t, render(t, path), "HTTPRoute", "private-mail")["spec"])
		if fault := webPagesFault(sequence(t, spec["rules"])); fault != "" {
			t.Fatalf("%s: %s", path, fault)
		}
	}
}

// Each change that would open a page, or close a mail app's path, is refused.
func TestWebPagesFaultRefusesEveryOpening(t *testing.T) {
	rule := func(backend, matches []any) any {
		result := map[string]any{"backendRefs": backend}
		if matches != nil {
			result["matches"] = matches
		}
		return result
	}
	with := func(added ...any) []any { return append(slices.Clone(openPaths), added...) }
	signOn := rule(signOnBackend, nil)
	if fault := webPagesFault([]any{rule(mailServerBackend, openPaths), signOn}); fault != "" {
		t.Fatalf("the reviewed rules must pass, got: %s", fault)
	}
	for name, rules := range map[string][]any{
		"the catch-all leads to the server":    {rule(mailServerBackend, openPaths), rule(mailServerBackend, nil)},
		"an empty match list":                  {rule(mailServerBackend, []any{}), signOn},
		"no catch-all":                         {rule(mailServerBackend, openPaths)},
		"two catch-alls":                       {rule(mailServerBackend, openPaths), signOn, signOn},
		"both backends on one rule":            {rule(append(slices.Clone(mailServerBackend), signOnBackend...), openPaths), signOn},
		"another open path":                    {rule(mailServerBackend, with(openPath("Exact", "/login"))), signOn},
		"the root prefix":                      {rule(mailServerBackend, with(openPath("PathPrefix", "/"))), signOn},
		"a listed path as a prefix":            {rule(mailServerBackend, append(openPaths[:2:2], append([]any{openPath("PathPrefix", "/auth/token")}, openPaths[3:]...)...)), signOn},
		"a regular expression":                 {rule(mailServerBackend, with(openPath("RegularExpression", "/jmap.*"))), signOn},
		"a match without a path":               {rule(mailServerBackend, with(map[string]any{"method": "GET"})), signOn},
		"a match on a header as well":          {rule(mailServerBackend, with(map[string]any{"path": map[string]any{"type": "Exact", "value": "/healthz/ready"}, "headers": []any{map[string]any{"name": "a", "value": "b"}}})), signOn},
		"a direct path served only to Bulwark": {rule(mailServerBackend, append(slices.Clone(openPaths[:len(openPaths)-1]), map[string]any{"path": map[string]any{"type": "Exact", "value": "/healthz/ready"}, "headers": bulwarkOriginHeaders})), signOn},
		"an open path in a rule of its own":    {rule(mailServerBackend, openPaths), rule(mailServerBackend, []any{openPath("PathPrefix", "/admin")}), signOn},
		"a mail app's path dropped":            {rule(mailServerBackend, openPaths[1:]), signOn},
		"a mail app's path given twice":        {rule(mailServerBackend, append([]any{openPaths[1]}, openPaths[1:]...)), signOn},
		"a rewrite on the open rule":           {map[string]any{"backendRefs": mailServerBackend, "matches": openPaths, "filters": []any{map[string]any{"type": "URLRewrite"}}}, signOn},
		"a mirror on the open rule":            {map[string]any{"backendRefs": mailServerBackend, "matches": openPaths, "filters": []any{map[string]any{"type": "RequestMirror"}}}, signOn},
		"a mail app's path behind the sign-on": {rule(mailServerBackend, openPaths), rule(signOnBackend, []any{openPath("Exact", "/jmap/session")}), signOn},
	} {
		if webPagesFault(rules) == "" {
			t.Errorf("%s was accepted", name)
		}
	}
}

// Requests that passed the sign-on reach the server from the auth-proxy, through
// the same port as the Gateway's. Nothing else in the pod is opened to it.
func TestOnlyTheGatewayAndTheAuthProxyReachTheWebPages(t *testing.T) {
	for path, port := range map[string]string{
		"k8s/bases/infrastructure/stalwart/administration":        "8080",
		"k8s/bases/infrastructure/stalwart/client-identity/proxy": "8081",
	} {
		policy := mapping(t, object(t, render(t, path), "CiliumNetworkPolicy", "private-mail")["spec"])
		if want := webIngress(port); !reflect.DeepEqual(policy["ingress"], want) {
			t.Fatalf("%s: only the Gateway and the auth-proxy may reach the web pages\n got: %v\nwant: %v", path, policy["ingress"], want)
		}
	}
}

func webIngress(port string) []any {
	ports := []any{map[string]any{"ports": []any{map[string]any{"port": port, "protocol": "TCP"}}}}
	return []any{
		map[string]any{"fromEntities": []any{"ingress"}, "toPorts": ports},
		map[string]any{
			"fromEndpoints": []any{map[string]any{"matchLabels": map[string]any{"k8s:io.kubernetes.pod.namespace": "oauth2-proxy", "app": "auth-proxy"}}},
			"toPorts":       ports,
		},
	}
}
