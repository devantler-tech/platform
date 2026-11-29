package main

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func fixture() inputs {
	return inputs{settings: settings{Domain: "example.test", Hostname: "mail.example.test", Maintainer: "maintainer", Agent: "agents", Administrator: "operator"}, administratorPassword: strings.Repeat("A", 40), maintainerPassword: strings.Repeat("B", 40), agentPassword: strings.Repeat("C", 40), relayUsername: "AKIAEXAMPLE000000000", relayPassword: testRelayPassword}
}

func TestPrivateInputsCannotChangePolicyOrInjectExpressions(t *testing.T) {
	for _, change := range []func(*inputs){
		func(v *inputs) { v.Domain = "example.test' || true" },
		func(v *inputs) {
			v.Domain = "example.invalid"
			v.Hostname = "mail.example.invalid"
			v.Maintainer = "denied"
		},
		func(v *inputs) { v.Hostname = "mail.other.test" },
		func(v *inputs) { v.Maintainer = "maintainer+tag" },
		func(v *inputs) { v.Agent = v.Maintainer },
		func(v *inputs) { v.Administrator = v.Agent },
		func(v *inputs) { v.agentPassword = "short" },
		func(v *inputs) { v.maintainerPassword += "\n" },
		func(v *inputs) { v.administratorPassword = v.agentPassword },
		func(v *inputs) { v.relayUsername = "" },
		func(v *inputs) { v.relayUsername = "akiaexample000000000" },
		func(v *inputs) { v.relayUsername = "AKIAEXAMPLE000000000' || true" },
		func(v *inputs) { v.relayUsername += "\n" },
		func(v *inputs) { v.relayPassword = "" },
		func(v *inputs) { v.relayPassword = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY" },
		func(v *inputs) { v.relayPassword = relayPasswordWithVersion(0x02) },
		func(v *inputs) { v.relayPassword = v.relayPassword[:43] },
		func(v *inputs) { v.relayPassword += "\n" },
	} {
		v := fixture()
		change(&v)
		if _, err := render(v); err == nil {
			t.Fatal("unsafe configuration accepted")
		}
	}
}

func TestPlanPreservesIdentitiesAndRestrictsLocalRecipients(t *testing.T) {
	v := fixture()
	v.domainID = "b"
	b, err := render(v)
	if err != nil {
		t.Fatal(err)
	}
	var operations []map[string]any
	removals := 0
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var op map[string]any
		if err = json.Unmarshal([]byte(line), &op); err != nil {
			t.Fatal(err)
		}
		// The plan may hold two removals: the implicit-TLS submission listener, by
		// its unique name, when the deployment does not serve it, and the mail
		// domain's signing keys, by its ID.
		if op["@type"] == "destroy" {
			removals++
			if !reflect.DeepEqual(op, map[string]any{"@type": "destroy", "object": "NetworkListener", "value": map[string]any{"name": "submissions"}}) &&
				!reflect.DeepEqual(op, map[string]any{"@type": "destroy", "object": "DkimSignature", "value": map[string]any{"domainId": "b"}}) {
				t.Fatal("configuration destroys existing mail")
			}
		}
		operations = append(operations, op)
	}
	if removals != 2 || len(operations) < 8 {
		t.Fatal("configuration families missing")
	}
	for _, want := range []string{
		`"@type":"Replace"`,
		`"jmapEmailGet":true`, `"mustMatchSender":{"else":"true","match":{}}`,
		`"tlsImplicit":true`, `"useTls":true`,
		`authenticated_as == 'agents@example.test'`, `rcpt == 'maintainer@example.test'`,
		`'denied@example.invalid'`, `starts_with(path, '/jmap/upload/')`,
	} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("missing policy %s", want)
		}
	}
	var servicePermissions map[string]any
	for _, op := range operations {
		if op["object"] == "Account" && op["id"] == "#agents" {
			servicePermissions = op["value"].(map[string]any)["permissions"].(map[string]any)
		}
	}
	if servicePermissions["@type"] != "Replace" {
		t.Fatal("service identity retained inherited permissions")
	}
	enabled := servicePermissions["enabledPermissions"].(map[string]any)
	for _, forbidden := range []string{"jmapEmailCreate", "jmapEmailUpdate", "jmapEmailDestroy", "jmapEmailImport", "jmapEmailSubmissionCreate", "sysAccountUpdate", "sysAppPasswordCreate"} {
		if _, present := enabled[forbidden]; present {
			t.Fatalf("unsafe service permission %s", forbidden)
		}
	}
	for _, forbidden := range []string{`"emailTtl"`, `"autoExpunge"`} {
		if strings.Contains(string(b), forbidden) {
			t.Fatalf("unsafe permission or personal retention %s", forbidden)
		}
	}
}
