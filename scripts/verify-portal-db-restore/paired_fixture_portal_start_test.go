package main

import (
	"encoding/base64"
	"reflect"
	"strings"
	"testing"
)

func TestRestoredPortalBootsWithTheBoundLowPrivilegeSettings(t *testing.T) {
	binding := newPairedReplayEvidenceFixture(t).proof.Binding
	const password = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	source := pairedFixtureSecret(binding, fixturePairedNamespace, pairedFixtureRuntimeSecret,
		"kubernetes.io/basic-auth", map[string]string{"username": "portal_runtime", "password": password})
	source["metadata"].(object)["uid"] = brokerTestUID(1)
	source["metadata"].(object)["labels"].(object)["cnpg.io/reload"] = "true"
	registration := fixturePortalSettings(binding, source)
	settings, err := base64.StdEncoding.DecodeString(str(registration, "data", "settings"))
	if err != nil {
		t.Fatal(err)
	}
	keys := []string{
		"PORTAL_DATABASE_URL=postgresql://portal_runtime:" + password + "@portal-restore-rw:5432/portal?sslmode=verify-full&sslrootcert=%2Frun%2Ffixture-portal-db%2Fca.crt",
		"PORTAL_CLIENT_SECRET_PROJECTION_FILE=/run/fixture-portal-oidc/client-secret",
		"PORTAL_CALLBACK_URL=https://portal-restore." + fixturePairedNamespace + ".svc.cluster.local/callback",
		"PORTAL_OIDC_ISSUER=https://dex-restore." + fixturePairedNamespace + ".svc.cluster.local",
	}
	for _, line := range keys {
		if !strings.Contains(string(settings), line+"\n") {
			t.Fatal("the runtime projection omitted the restored authority")
		}
	}
	if strings.Contains(string(settings), "STRIPE") || strings.Contains(string(settings), "REMOVAL") ||
		str(registration, "metadata", "namespace") != fixturePairedNamespace || registration["immutable"] != true {
		t.Fatal("the restored account received side-effect settings or mutable projections")
	}
	for _, replacement := range []string{"postgres", "portal_migrator"} {
		source["data"].(object)["username"] = base64.StdEncoding.EncodeToString([]byte(replacement))
		if fixturePortalSettings(binding, source) != nil {
			t.Fatal("an elevated role was accepted")
		}
	}
}

func TestRestoredPortalReceivesNoIngressDuringBackendStartup(t *testing.T) {
	run := fixturePairedRun
	portal := fixturePortalSelector(run)
	database := pairedPortalSelector()
	database[ownerKey] = run
	broker := pairedFixtureBrokerSelector(run)
	policies := pairedFixturePortalPolicies(run, fixturePairedNamespace)
	for _, policy := range policies {
		if value(policy, "spec", "ingress") != nil {
			selector := value(policy, "spec", "endpointSelector")
			if !reflect.DeepEqual(selector, object{"matchLabels": database}) &&
				!reflect.DeepEqual(selector, object{"matchLabels": broker}) {
				t.Fatal("an ingress policy selects endpoints outside the exact database or broker")
			}
		}
		if value(policy, "spec", "ingressDeny") != nil || value(policy, "spec", "egressDeny") != nil ||
			str(policy, "metadata", "namespace") != fixturePairedNamespace {
			t.Fatal("the backend startup altered or escaped the hold")
		}
	}
	service := pairedFixturePortalService(run, fixturePairedNamespace)
	if str(service, "spec", "type") != "ClusterIP" ||
		str(service, "metadata", "name") == pairedFixturePortalAppName ||
		!reflect.DeepEqual(value(service, "spec", "selector"), portal) {
		t.Fatal("the backend Service could serve as the public portal route")
	}
}
