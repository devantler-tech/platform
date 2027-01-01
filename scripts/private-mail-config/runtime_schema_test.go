package main

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

// TestSelectedRuntimeEmitsItsNativeSchema protects policy and asset selection across both APIs.
func TestSelectedRuntimeEmitsItsNativeSchema(t *testing.T) {
	for _, version := range []string{"0.16.27", "1.2.1", "1.3.2"} {
		t.Run(version, func(t *testing.T) {
			settings := strings.Replace(aliasesSettings, "{", `{"runtimeVersion":"`+version+`",`, 1)
			inventory := receivingInventory(nil, nil)
			if version != "0.16.27" {
				listener := inventoryListener(inventory)
				listener["implicitTls"] = listener["tlsImplicit"]
				delete(listener, "tlsImplicit")
			}
			input, output := aliasInputs(t, settings, inventory)
			var log bytes.Buffer
			if command([]string{"--input-dir", input, "--output-file", output}, &log) != 0 {
				t.Fatalf("reviewed runtime schema refused: %s", &log)
			}
			_, ops := readMailTestPlan(t, output)
			domainFlag, listenerFlag, appFlag, interval, aliasFlag := "isEnabled", "tlsImplicit", "enabled", "autoUpdateFrequency", "enabled"
			if version != "0.16.27" {
				domainFlag, listenerFlag, appFlag, interval, aliasFlag = "enable", "implicitTls", "enable", "autoUpdateInterval", "enable"
			}
			found := map[string]bool{}
			for _, op := range ops {
				switch op.Object {
				case "Domain":
					d := op.Value["domain"].(map[string]any)
					if d[domainFlag] != true || len(d) != 7 {
						t.Fatal("domain schema or relay policy changed")
					}
					found["domain"] = true
				case "NetworkListener":
					if op.Type == "destroy" {
						continue
					}
					l := op.Value["imap"].(map[string]any)
					// Without a mail load balancer address the listener trusts no PROXY source, explicitly.
					trust, ok := l["overrideProxyTrustedNetworks"].(map[string]any)
					if l[listenerFlag] != true || l["useTls"] != true || !ok || len(trust) != 0 || len(l) != 6 {
						t.Fatal("implicit TLS schema changed")
					}
					found["listener"] = true
				case "Application":
					a := op.Value["webadmin"].(map[string]any)
					if a[appFlag] != true || a[interval] != float64(2592000000) || len(a) != 7 {
						t.Fatal("application schema changed")
					}
					digest := "d67e68caba02024301c79da9f15fe465de9bf5382cee54bdf9c309a97b4179a5"
					if version != "0.16.27" {
						digest = "67747ac37788cde992db0ba8ee1b33ce3e56d956524ab124d37638d52566be70"
					}
					if version == "1.3.2" {
						digest = "1a9ea0607c6124d70b11db1783df87ea459b7dd6a5ef68d2b0a0cee868978a31"
					}
					if a["resourceUrl"] != "file:///usr/local/share/stalwart/webui-"+digest+".zip" {
						t.Fatal("runtime and administration asset mismatch")
					}
					found["application"] = true
				case "Http":
					if version != "0.16.27" {
						if op.Value["clientIpSource"] != "peer" || op.Value["forwardedHops"] != float64(1) {
							t.Fatal("untrusted forwarded identity enabled")
						}
						if _, exists := op.Value["useXForwarded"]; exists {
							t.Fatal("legacy identity field emitted")
						}
					} else if op.Value["useXForwarded"] != false {
						t.Fatal("legacy identity policy changed")
					}
					found["http"] = true
				case "MtaRoute":
					host, foreign := "address", "host"
					if version != "0.16.27" {
						host, foreign = "host", "address"
					}
					r := op.Value["ses"].(map[string]any)
					username, secret, properties := r["authUsername"], r["authSecret"], 9
					if version == "1.3.2" {
						auth := r["auth"].(map[string]any)
						if len(auth) != 3 || auth["@type"] != "Basic" {
							t.Fatal("relay sign-in is no longer a user name and a password")
						}
						username, secret, properties = auth["username"], auth["secret"], 8
					}
					if op.Type != "upsert" || len(op.Value) != 1 || len(r) != properties || r["@type"] != "Relay" || r["name"] != "ses" ||
						r[host] != "email-smtp.eu-central-1.amazonaws.com" || r[foreign] != nil || r["port"] != float64(587) ||
						r["protocol"] != "smtp" || r["implicitTls"] != false || r["allowInvalidCerts"] != false ||
						username != "AKIAEXAMPLE000000000" || !reflect.DeepEqual(secret, map[string]any{"@type": "File", "filePath": "/etc/private-mail-relay/password"}) {
						t.Fatal("relay route schema, endpoint or credential changed")
					}
					found["route"] = true
				case "MtaTlsStrategy":
					s := op.Value["ses-tls"].(map[string]any)
					if op.Type != "upsert" || len(op.Value) != 1 || len(s) != 5 || s["name"] != "ses-tls" || s["startTls"] != "require" ||
						s["allowInvalidCerts"] != false || s["dane"] != "disable" || s["mtaSts"] != "disable" {
						t.Fatal("relay TLS is no longer required and verified")
					}
					found["tls"] = true
				case "MtaOutboundStrategy":
					route, _ := json.Marshal(op.Value["route"])
					tls, _ := json.Marshal(op.Value["tls"])
					if op.Type != "update" || len(op.Value) != 2 ||
						string(route) != `{"else":"'ses'","match":{"0":{"if":"is_local_domain(rcpt_domain)","then":"'local'"}}}` ||
						string(tls) != `{"else":"'ses-tls'","match":{}}` {
						t.Fatal("remote delivery can bypass the relay or its TLS strategy")
					}
					found["outbound"] = true
				case "Account":
					if op.Type != "create" {
						continue
					}
					m := op.Value["maintainer"].(map[string]any)
					a := m["aliases"].(map[string]any)["0"].(map[string]any)
					if a[aliasFlag] != true || len(a) != 4 {
						t.Fatal("receiving alias schema changed")
					}
					p := m["permissions"].(map[string]any)["enabledPermissions"].(map[string]any)
					wantCount := 242
					if version != "0.16.27" {
						wantCount = 246
					}
					if len(p) != wantCount || p["authenticate"] != true || p["jmapEmailGet"] != true || p["sysAccountUpdate"] != nil || p["sysAppPasswordUpdate"] != nil || p["sysApiKeyUpdate"] != nil {
						t.Fatal("mailbox grants broadened or incomplete")
					}
					found["account"] = true
				}
			}
			if len(found) != 8 {
				t.Fatal("runtime schema families not covered")
			}
		})
	}
}

// TestRuntimeVersionRefusesUnknownOrAmbiguousInputs prevents unsafe selector fallbacks.
func TestRuntimeVersionRefusesUnknownOrAmbiguousInputs(t *testing.T) {
	for _, version := range []string{"1.0.2", "1.0.3", "1.2.0", "1.2.2", "0.16.28"} {
		if _, err := schemaFor(version); err == nil {
			t.Fatalf("unsupported runtime %s has a profile", version)
		}
	}
	for _, member := range []string{`"runtimeVersion":""`, `"runtimeVersion":null`, `"runtimeVersion":1`, `"runtimeVersion":"1.0.3"`, `"runtimeVersion":"1.2.1","runtimeVersion":"0.16.27"`} {
		input, output := aliasInputs(t, strings.Replace(aliasesSettings, "{", "{"+member+",", 1), receivingInventory(nil, nil))
		if command([]string{"--input-dir", input, "--output-file", output}, &bytes.Buffer{}) == 0 {
			t.Fatal("unsupported runtime created a plan")
		}
		if _, err := os.Stat(output); !os.IsNotExist(err) {
			t.Fatal("refused runtime left an output")
		}
	}
}

// TestSchemaSelectionRefusesForeignOrMixedListenerFields rejects cross-version TLS declarations.
func TestSchemaSelectionRefusesForeignOrMixedListenerFields(t *testing.T) {
	for _, version := range []string{"0.16.27", "1.2.1", "1.3.2"} {
		for _, mixed := range []bool{false, true} {
			inventory := receivingInventory(nil, nil)
			l := inventoryListener(inventory)
			if version == "0.16.27" {
				l["implicitTls"] = true
				if !mixed {
					delete(l, "tlsImplicit")
				}
			} else if mixed {
				l["implicitTls"] = true
			}
			settings := strings.Replace(aliasesSettings, "{", `{"runtimeVersion":"`+version+`",`, 1)
			input, output := aliasInputs(t, settings, inventory)
			if command([]string{"--input-dir", input, "--output-file", output}, &bytes.Buffer{}) == 0 {
				t.Fatal("foreign or mixed native schema accepted")
			}
		}
	}
}

// TestSchemaSelectionRefusesForeignNullFields prevents null values from hiding mixed schemas.
func TestSchemaSelectionRefusesForeignNullFields(t *testing.T) {
	for _, version := range []string{"0.16.27", "1.2.1", "1.3.2"} {
		for _, family := range []string{"listener", "application"} {
			app := applicationInventoryFixture()
			inventory := withApplicationInventory(inventoryFixture(), app)
			if version != "0.16.27" {
				l := inventoryListener(inventory)
				l["implicitTls"] = true
				delete(l, "tlsImplicit")
				app["enable"] = true
				delete(app, "enabled")
				app["resourceUrl"] = "https://github.com/stalwartlabs/webui/releases/download/v2/webui.zip"
			}
			baseline, err := json.Marshal(inventory)
			if err != nil || validateInventoryFor(baseline, version) != nil {
				t.Fatalf("%s %s positive control refused before adding a foreign field", version, family)
			}
			if family == "listener" {
				field := "implicitTls"
				if version != "0.16.27" {
					field = "tlsImplicit"
				}
				inventoryListener(inventory)[field] = nil
			} else {
				field := "enable"
				if version != "0.16.27" {
					field = "enabled"
				}
				app[field] = nil
			}
			raw, err := json.Marshal(inventory)
			if err != nil {
				t.Fatal(err)
			}
			if validateInventoryFor(raw, version) == nil {
				t.Fatalf("%s %s accepted a foreign null field", version, family)
			}
		}
	}
}

// TestNewRuntimeReceivingAliasesStayWithTheirOwner prevents alias reassignment and ambiguous readback.
func TestNewRuntimeReceivingAliasesStayWithTheirOwner(t *testing.T) {
	for _, wrong := range []bool{false, true} {
		alias := map[string]any{"name": "former-a", "domainId": "domain", "enable": true, "description": nil}
		name := "maintainer"
		if wrong {
			name = "someone"
		}
		account := receivingOwner("user", name, map[string]any{"0": alias})
		inventory := receivingInventory([]map[string]any{account}, nil)
		l := inventoryListener(inventory)
		l["implicitTls"] = l["tlsImplicit"]
		delete(l, "tlsImplicit")
		settings := strings.Replace(aliasesSettings, "{", `{"runtimeVersion":"1.2.1",`, 1)
		// The retained set must match completely; this fixture declares one alias.
		settings = strings.Replace(settings, `["former-a","former-b"]`, `["former-a"]`, 1)
		input, output := aliasInputs(t, settings, inventory)
		result := command([]string{"--input-dir", input, "--output-file", output}, &bytes.Buffer{})
		if (result == 0) == wrong {
			t.Fatal("native alias ownership did not fence the plan")
		}
	}
	want := map[string]any{"0": map[string]any{"name": "former-a", "domainId": "domain", "enable": true, "description": nil}}
	if !receivingAliasesMatch(want, want) {
		t.Fatal("native receiving alias readback refused")
	}
	for _, actual := range []map[string]any{
		{"0": map[string]any{"name": "former-a", "domainId": "domain", "enabled": true, "description": nil}},
		{"0": map[string]any{"name": "former-a", "domainId": "domain", "enable": false, "description": nil}},
		{"0": map[string]any{"name": "former-a", "domainId": "domain", "enable": true, "enabled": true, "description": nil}},
	} {
		if receivingAliasesMatch(want, actual) {
			t.Fatal("foreign, disabled or mixed receiving alias accepted")
		}
	}
}

// TestNativeInventoryAndClientIdentityFollowTheSelectedSchema preserves explicit identity trust.
func TestNativeInventoryAndClientIdentityFollowTheSelectedSchema(t *testing.T) {
	for _, version := range []string{"0.16.27", "1.2.1", "1.3.2"} {
		request, err := inventoryRequestFor(version)
		if err != nil {
			t.Fatal(err)
		}
		implicit, enabled := `"tlsImplicit"`, `"enabled"`
		if version != "0.16.27" {
			implicit, enabled = `"implicitTls"`, `"enable"`
		}
		if !bytes.Contains(request, []byte(implicit)) || !bytes.Contains(request, []byte(enabled)) {
			t.Fatal("native inventory requests foreign properties")
		}
		for _, forwarded := range []bool{false, true} {
			v := fixture()
			v.RuntimeVersion, v.UseForwardedClientIP = version, forwarded
			plan, err := render(v)
			if err != nil {
				t.Fatal(err)
			}
			ops, err := planOperations(plan)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, op := range ops {
				if op.Object != "Http" {
					continue
				}
				found = true
				if version != "0.16.27" {
					want := "peer"
					if forwarded {
						want = "xForwardedFor"
					}
					if op.Value["clientIpSource"] != want {
						t.Fatal("forwarded client identity changed")
					}
				} else if op.Value["useXForwarded"] != forwarded {
					t.Fatal("legacy client identity changed")
				}
			}
			if !found {
				t.Fatal("no HTTP policy")
			}
			v.UseProxyClientIP = true
			if _, err := render(v); (err == nil) == forwarded {
				t.Fatal("mutually exclusive identity sources changed")
			}
		}
	}
}

// TestNewRuntimeAcceptsItsNativeFactoryInterface permits the verified fresh-server baseline.
func TestNewRuntimeAcceptsItsNativeFactoryInterface(t *testing.T) {
	app := applicationInventoryFixture()
	app["enable"] = true
	delete(app, "enabled")
	app["resourceUrl"] = "https://github.com/stalwartlabs/webui/releases/download/v2/webui.zip"
	inventory := withApplicationInventory(inventoryFixture(), app)
	l := inventoryListener(inventory)
	l["implicitTls"] = true
	delete(l, "tlsImplicit")
	raw, err := json.Marshal(inventory)
	if err != nil {
		t.Fatal(err)
	}
	if validateInventoryFor(raw, "1.2.1") != nil {
		t.Fatal("native 1.2.1 factory interface refused")
	}
}

// TestTheNextVersionDeclaresTheDeployedPolicy changes what 1.3.2 takes otherwise in the
// plan of 1.2.1: the relay's sign-in and the interface. So nothing else can differ.
func TestTheNextVersionDeclaresTheDeployedPolicy(t *testing.T) {
	v := productionFixture()
	v.webHostname = "web." + v.Domain
	plans := map[string][]operation{}
	for _, version := range []string{"1.2.1", "1.3.2"} {
		v.RuntimeVersion = version
		plan, err := render(v)
		if err != nil {
			t.Fatal(err)
		}
		if plans[version], err = planOperations(plan); err != nil {
			t.Fatal(err)
		}
	}
	changed := 0
	for _, op := range plans["1.2.1"] {
		switch op.Object {
		case "MtaRoute":
			route := op.Value["ses"].(map[string]any)
			route["auth"] = map[string]any{"@type": "Basic", "username": route["authUsername"], "secret": route["authSecret"]}
			delete(route, "authUsername")
			delete(route, "authSecret")
			changed++
		case "Application":
			op.Value["webadmin"].(map[string]any)["resourceUrl"] = "file://" + applicationAssetPath("1a9ea0607c6124d70b11db1783df87ea459b7dd6a5ef68d2b0a0cee868978a31")
			changed++
		}
	}
	if changed != 2 || !reflect.DeepEqual(plans["1.2.1"], plans["1.3.2"]) {
		t.Fatal("1.3.2 declares another policy than 1.2.1")
	}
}

// TestTheCandidateDeclaresTheDeployedPolicy renames what 1.2.1 calls otherwise in the
// deployed plan. The result is the candidate's plan, so it can drop or weaken nothing.
func TestTheCandidateDeclaresTheDeployedPolicy(t *testing.T) {
	first, replay := productionFixture(), productionFixture()
	first.webHostname = "web." + first.Domain
	replay.MaintainerAliases = []string{"former-a", "former-b"}
	replay.domainID = "b"
	replay.accountIDs = map[string]string{replay.Maintainer: "c", replay.Agent: "d", replay.Administrator: "e"}
	for _, v := range []inputs{first, replay} {
		plans := map[string][]operation{}
		for _, version := range []string{"0.16.27", "1.2.1", "1.3.2"} {
			v.RuntimeVersion = version
			plan, err := render(v)
			if err != nil {
				t.Fatal(err)
			}
			if plans[version], err = planOperations(plan); err != nil {
				t.Fatal(err)
			}
		}
		never := map[string]any{"match": map[string]any{}, "else": "false"}
		rename := func(value map[string]any, from, to string) {
			value[to] = value[from]
			delete(value, from)
		}
		expected := []operation{}
		for _, op := range plans["0.16.27"] {
			switch op.Object {
			case "Domain":
				rename(op.Value["domain"].(map[string]any), "isEnabled", "enable")
			case "NetworkListener":
				for _, listener := range op.Value {
					if op.Type != "destroy" {
						rename(listener.(map[string]any), "tlsImplicit", "implicitTls")
					}
				}
			case "Account":
				accounts := []any{op.Value}
				if op.Type == "create" {
					accounts = []any{op.Value["administrator"], op.Value["maintainer"], op.Value["agents"]}
				}
				for _, account := range accounts {
					account := account.(map[string]any)
					if aliases, declared := account["aliases"].(map[string]any); declared {
						for _, alias := range aliases {
							rename(alias.(map[string]any), "enabled", "enable")
						}
					}
					// Only the maintainer's list differs; the agents' is the same in both.
					permissions, _ := account["permissions"].(map[string]any)
					list, _ := permissions["enabledPermissions"].(map[string]any)
					if len(list) == 242 {
						for _, name := range []string{"jmapPrincipalCreate", "jmapPrincipalDestroy", "jmapPrincipalUpdate", "sysArchivedItemCreate", "sysSpamTrainingSampleUpdate"} {
							delete(list, name)
						}
						for _, name := range []string{"imapMetadataGet", "imapMetadataPrivate", "imapMetadataSet", "jmapMetadataGet", "jmapMetadataPrivate", "jmapMetadataSet", "sysOAuthGrantDestroy", "sysOAuthGrantGet", "sysOAuthGrantQuery"} {
							list[name] = true
						}
					}
				}
			case "Http":
				op.Value["clientIpSource"], op.Value["forwardedHops"] = "peer", float64(1)
				delete(op.Value, "useXForwarded")
			case "Application":
				app := op.Value["webadmin"].(map[string]any)
				rename(app, "enabled", "enable")
				rename(app, "autoUpdateFrequency", "autoUpdateInterval")
				app["resourceUrl"] = "file://" + applicationAssetPath("67747ac37788cde992db0ba8ee1b33ce3e56d956524ab124d37638d52566be70")
			case "MtaRoute":
				rename(op.Value["ses"].(map[string]any), "address", "host")
			case "SenderAuth":
				delete(op.Value, "dkimSignDomain")
			case "MtaStageData":
				op.Value["dkimSignDomain"] = never
			case "SpamSettings":
				op.Value["spamFilterRulesUrl"] = "file://" + spamRulesV1Path
				expected = append(expected,
					operation{Type: "update", Object: "Encryption", Value: map[string]any{"gatewayEnable": false, "harvestKeys": never}},
					operation{Type: "update", Object: "Calendar", Value: map[string]any{"shareFreeBusy": false}},
					operation{Type: "update", Object: "Asn", Value: map[string]any{"@type": "Resource", "asnUrls": map[string]any{}, "geoUrls": map[string]any{}}})
			}
			expected = append(expected, op)
		}
		if len(expected) != len(plans["1.2.1"]) {
			t.Fatalf("the candidate declares %d operations, want %d", len(plans["1.2.1"]), len(expected))
		}
		for i, op := range plans["1.2.1"] {
			if !reflect.DeepEqual(op, expected[i]) {
				t.Errorf("the candidate's %s differs from the deployed policy", op.Object)
			}
		}
	}
}
