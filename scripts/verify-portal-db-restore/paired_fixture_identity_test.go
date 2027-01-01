package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"reflect"
	"strings"
	"testing"
)

const fixtureGuardTestIP = "10.96.40.17"

func TestPairedFixtureIdentityPlanUsesPrivateRouteAndRuntimeCredentials(t *testing.T) {
	k, authority := pairedIdentityPlanFixture(t, "")
	plan, err := k.planPairedFixtureIdentity(fixturePairedRun, authority, fixtureGuardTestIP)
	if err != nil {
		t.Fatal(err)
	}
	items, _ := plan["items"].([]object)
	if len(items) != 4 {
		t.Fatal("expected scoped database connectivity, one service and one deployment")
	}
	for _, item := range items {
		if str(item, "metadata", "namespace") != fixturePairedNamespace || str(item, "metadata", "labels", ownerKey) != fixturePairedRun {
			t.Fatal("identity resource left the run namespace")
		}
	}
	identity := pairedIdentitySelector(fixturePairedRun)
	database := object{ownerKey: fixturePairedRun, "cnpg.io/cluster": "identity-restore", "cnpg.io/instanceRole": "primary"}
	egress, _ := value(items[0], "spec", "egress").([]any)
	ingress, _ := value(items[1], "spec", "ingress").([]any)
	if str(items[0], "kind") != "CiliumNetworkPolicy" || !reflect.DeepEqual(value(items[0], "spec", "endpointSelector", "matchLabels"), identity) ||
		len(egress) != 3 || !reflect.DeepEqual(egress[0], object{
		"toEndpoints": []any{object{"matchLabels": database}}, "toPorts": pairedTCPPorts(5432),
	}) || !reflect.DeepEqual(egress[1], object{
		"toEndpoints": []any{object{"matchLabels": object{ownerKey: fixturePairedRun, "app.kubernetes.io/component": "guard-restore"}}},
		"toPorts":     pairedTCPPorts(8443),
	}) || !reflect.DeepEqual(egress[2], pairedDNSRule(
		"identity-restore-rw."+fixturePairedNamespace+".svc.cluster.local",
		"guard-restore."+fixturePairedNamespace+".svc.cluster.local")) ||
		len(ingress) != 1 || !reflect.DeepEqual(value(items[1], "spec", "endpointSelector", "matchLabels"), database) ||
		!reflect.DeepEqual(ingress[0], object{"fromEndpoints": []any{object{"matchLabels": identity}}, "toPorts": pairedTCPPorts(5432)}) {
		t.Fatal("the provider can reach beyond its isolated database and guard")
	}
	service := items[2]
	ports, _ := value(service, "spec", "ports").([]any)
	if str(service, "kind") != "Service" || str(service, "spec", "type") != "ClusterIP" ||
		str(service, "metadata", "name") != "accounts-restore" || value(service, "spec", "externalIPs") != nil ||
		!reflect.DeepEqual(value(service, "spec", "selector"), identity) ||
		!reflect.DeepEqual(ports, []any{object{"name": "https", "protocol": "TCP", "port": 443, "targetPort": 8443}}) {
		t.Fatal("the held service exposed a public or incorrect route")
	}
	pod, _ := value(items[3], "spec", "template", "spec").(object)
	volumes, _ := pod["volumes"].([]any)
	verifiedCAProjection, verifiedGuardCA := false, false
	for _, entry := range volumes {
		volume := entry.(object)
		if str(volume, "name") == "database-ca" {
			verifiedCAProjection = str(volume, "secret", "secretName") == "identity-restore-server" &&
				reflect.DeepEqual(value(volume, "secret", "items"), []any{object{"key": "ca.crt", "path": "ca.crt"}})
		}
		if str(volume, "name") == "guard-ca" {
			verifiedGuardCA = str(volume, "secret", "secretName") == "paired-fixture-guard-trust" &&
				reflect.DeepEqual(value(volume, "secret", "items"), []any{object{"key": "ca.crt", "path": "ca.crt"}})
		}
	}
	if !verifiedCAProjection || !verifiedGuardCA || len(volumes) != 4 {
		t.Fatal("expected only the public CAs from the exact database and guard")
	}
	containers, _ := pod["containers"].([]any)
	if len(containers) != 1 || pod["automountServiceAccountToken"] != false ||
		value(pod, "securityContext", "runAsUser") != 1000 || value(pod, "securityContext", "fsGroup") != 1000 ||
		!reflect.DeepEqual(value(items[3], "spec", "template", "metadata", "labels"), identity) {
		t.Fatal("expected a single unprivileged pod with the exact service selector")
	}
	app := containers[0].(object)
	if str(app, "image") != "ghcr.io/zitadel/zitadel@sha256:4faf6b9c782592d2292f608baa730b9f93d24bba0104d0eb77475e7f6be95323" ||
		value(app, "securityContext", "readOnlyRootFilesystem") != true ||
		!reflect.DeepEqual(app["args"], []any{"start", "--tlsMode", "enabled", "--masterkeyFile", "/run/fixture-masterkey/masterkey"}) ||
		value(app, "envFrom") != nil {
		t.Fatal("expected the pinned native provider and file-based master key")
	}
	env, _ := app["env"].([]any)
	denylist := ""
	for _, entry := range env {
		name := str(entry.(object), "name")
		if strings.Contains(name, "_ADMIN_") || name == "ZITADEL_MASTERKEY" {
			t.Fatalf("unexpected privileged credential %q", name)
		}
		if name == "ZITADEL_HTTPCLIENT_DENYLIST" {
			denylist = str(entry.(object), "value")
		}
	}
	var controlDenied bool
	for _, entry := range strings.Split(denylist, ",") {
		prefix, err := netip.ParsePrefix(entry)
		if err != nil {
			continue
		}
		if prefix.Contains(netip.MustParseAddr(fixtureGuardTestIP)) {
			t.Fatal("the exact held callback remains unreachable")
		}
		controlDenied = controlDenied || prefix.Contains(netip.MustParseAddr("10.96.40.18"))
	}
	if !controlDenied {
		t.Fatal("the provider admitted a neighboring address")
	}
	for _, expected := range []object{
		{"name": "ZITADEL_EXTERNALDOMAIN", "value": "accounts-restore." + fixturePairedNamespace + ".svc.cluster.local"},
		{"name": "ZITADEL_DATABASE_POSTGRES_HOST", "value": "identity-restore-rw"},
		{"name": "ZITADEL_DATABASE_POSTGRES_USER_SSL_MODE", "value": "verify-full"},
		{"name": "ZITADEL_HTTPCLIENT_MAXREDIRECTS", "value": "0"},
		{"name": "SSL_CERT_FILE", "value": "/run/fixture-guard-ca/ca.crt"},
		{"name": "ZITADEL_DATABASE_POSTGRES_USER_PASSWORD",
			"valueFrom": object{"secretKeyRef": object{"name": "identity-restore-app", "key": "password"}}},
	} {
		found := false
		for _, entry := range env {
			found = found || reflect.DeepEqual(entry, expected)
		}
		if !found {
			t.Fatalf("expected identity setting %s", str(expected, "name"))
		}
	}
}

func TestPairedFixtureIdentityPlanRefusesChangedHoldOrDatabase(t *testing.T) {
	for _, fault := range []string{"wrong run", "changed namespace", "changed identity db", "hold changed during planning", "missing server trust", "foreign CA", "incorrect server names"} {
		t.Run(fault, func(t *testing.T) {
			k, authority := pairedIdentityPlanFixture(t, fault)
			run := fixturePairedRun
			if fault == "wrong run" {
				run = "customer-identity"
			}
			plan, err := k.planPairedFixtureIdentity(run, authority, fixtureGuardTestIP)
			expected := errRefused
			switch fault {
			case "changed namespace", "hold changed during planning":
				expected = refusal{"hold"}
			case "changed identity db":
				expected = refusal{"identity-restore"}
			case "missing server trust", "foreign CA", "incorrect server names":
				expected = refusal{"fixture-identity-database-trust"}
			}
			if !errors.Is(err, expected) || plan != nil {
				t.Fatal("an unverified pair produced an identity plan")
			}
		})
	}
}

func pairedIdentityPlanFixture(t *testing.T, fault string) (client, pairedRestoreAuthority) {
	t.Helper()
	authority, resources := pairedHoldEvidenceFixture(t)
	certificates := object{
		"serverCASecret": "identity-restore-server", "serverAltDNSNames": []any{"identity-restore-rw", "identity-restore-rw.portal-recovery-1234.svc"},
	}
	switch fault {
	case "missing server trust":
		certificates = nil
	case "foreign CA":
		certificates["serverCASecret"] = "business-site-portal-db-server"
	case "incorrect server names":
		certificates["serverAltDNSNames"] = []any{"business-site-portal-db-rw"}
	}
	resources[identityKey]["status"].(object)["certificates"] = certificates
	var policyReads int
	return client{ctx: t.Context(), command: func(_ context.Context, args []string, input []byte) ([]byte, error) {
		kind, name := pairedFixtureRead(t, args, input, fixturePairedNamespace)
		resource := resources[kind+"/"+name]
		switch {
		case kind == "namespaces" && fault == "changed namespace":
			resource["metadata"].(object)["uid"] = fixturePairedPortalServiceUID
		case name == "identity-restore" && fault == "changed identity db":
			resource["metadata"].(object)["generation"] = authority.Identity.Generation + 1
		case name == isolationPolicy:
			policyReads++
			if fault == "hold changed during planning" && policyReads > 1 {
				resource["metadata"].(object)["generation"] = 2
			}
		}
		return json.Marshal(resource)
	}}, authority
}
