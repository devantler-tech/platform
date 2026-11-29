package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
)

// TestTheServerMakesNoSigningKeys declares that the domain makes no keys of its own,
// in every schema. Automatic would make two, which only the signing settings then
// keep from being used.
func TestTheServerMakesNoSigningKeys(t *testing.T) {
	for _, version := range []string{"", "1.0.2", "1.0.3"} {
		v := productionFixture()
		v.RuntimeVersion = version
		op := planObjectsFor(t, v)["Domain"]
		domain, _ := op.Value["domain"].(map[string]any)
		if op.Type != "upsert" || !reflect.DeepEqual(domain["dkimManagement"], map[string]any{"@type": "Manual"}) {
			t.Fatalf("runtime %q: the domain makes its own signing keys: %v", version, domain["dkimManagement"])
		}
	}
}

// signingKeyRemovals returns every removal of signing keys that the plan command
// writes for the given stored domains.
func signingKeyRemovals(t *testing.T, version string, domains ...map[string]any) []operation {
	t.Helper()
	inventory := receivingInventory(nil, nil)
	methods := inventory["methodResponses"].([]any)
	ids, entries := []string{}, []any{}
	for _, domain := range domains {
		ids = append(ids, domain["id"].(string))
		entries = append(entries, map[string]any{"id": domain["id"], "name": domain["name"], "aliases": map[string]bool{}, "directoryId": nil})
	}
	methods[5].([]any)[1] = map[string]any{"ids": ids, "total": len(ids), "position": 0}
	methods[6].([]any)[1] = map[string]any{"list": entries, "notFound": []string{}}
	settings := replaySettings
	if version != "" {
		settings = strings.Replace(settings, "{", `{"runtimeVersion":"`+version+`",`, 1)
		listener := inventoryListener(inventory)
		listener["implicitTls"] = listener["tlsImplicit"]
		delete(listener, "tlsImplicit")
	}
	input, output := aliasInputs(t, settings, inventory)
	var log bytes.Buffer
	if command([]string{"--input-dir", input, "--output-file", output, "--hostname", "mail.example.test"}, &log) != 0 {
		t.Fatalf("runtime %q: the plan was refused: %s", version, &log)
	}
	plan, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	ops, err := planOperations(plan)
	if err != nil {
		t.Fatal(err)
	}
	var removals []operation
	for _, op := range ops {
		if op.Object == "DkimSignature" {
			removals = append(removals, op)
		}
	}
	return removals
}

// TestStoredSigningKeysOfTheMailDomainAreRemoved removes the keys an earlier setup's
// domain made, by that domain's own ID. It names no key on a fresh store, and never
// another domain's: a removal without a filter would match every key of the server.
func TestStoredSigningKeysOfTheMailDomainAreRemoved(t *testing.T) {
	mail := map[string]any{"id": "b", "name": "example.test"}
	other := map[string]any{"id": "c", "name": "other.test"}
	want := []operation{{Type: "destroy", Object: "DkimSignature", Value: map[string]any{"domainId": "b"}}}
	for _, version := range []string{"", "1.0.2", "1.0.3"} {
		for _, stored := range [][]map[string]any{{mail}, {mail, other}, {other, mail}} {
			if got := signingKeyRemovals(t, version, stored...); !reflect.DeepEqual(got, want) {
				t.Fatalf("runtime %q with %v removes %v, want %v", version, stored, got, want)
			}
		}
		for _, stored := range [][]map[string]any{nil, {other}} {
			if got := signingKeyRemovals(t, version, stored...); len(got) != 0 {
				t.Fatalf("runtime %q with %v removes %v, want nothing", version, stored, got)
			}
		}
	}
}

// TestSigningKeyReadbackRequiresThemGone lets the drift check report a key of the mail
// domain, whoever made it, and no other domain's.
func TestSigningKeyReadbackRequiresThemGone(t *testing.T) {
	v := productionFixture()
	v.domainID = "b"
	removal := planObjectsFor(t, v)["destroy DkimSignature"]
	removal.Object = "DkimSignature"
	for _, tc := range []struct {
		name   string
		stored []map[string]any
		valid  bool
	}{
		{"nothing stored", nil, true},
		{"a key of another domain", []map[string]any{{"id": "x", "domainId": "c"}}, true},
		{"a key of the mail domain", []map[string]any{{"id": "x", "domainId": "c"}, {"id": "y", "domainId": "b"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var call struct {
					Methods [][]json.RawMessage `json:"methodCalls"`
				}
				var method, tag string
				if json.NewDecoder(r.Body).Decode(&call) != nil || len(call.Methods) != 1 || json.Unmarshal(call.Methods[0][0], &method) != nil || json.Unmarshal(call.Methods[0][2], &tag) != nil || !strings.HasPrefix(method, "x:DkimSignature/") {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				// A private key is never asked for.
				if strings.Contains(string(call.Methods[0][1]), "privateKey") {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				ids := []any{}
				for _, key := range tc.stored {
					ids = append(ids, key["id"])
				}
				var result any = map[string]any{"list": append([]map[string]any{}, tc.stored...), "notFound": []any{}}
				if strings.HasSuffix(method, "/query") {
					result = map[string]any{"ids": ids, "total": len(ids), "position": 0}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"methodResponses": []any{[]any{method, result, tag}}})
			}))
			defer server.Close()
			m := management{client: server.Client(), url: server.URL, password: "synthetic-test-only"}
			if got := m.verifyOperation(context.Background(), removal, map[string]string{}) == nil; got != tc.valid {
				t.Fatalf("readback accepted=%v, want %v", got, tc.valid)
			}
		})
	}
}

// TestDomainReadbackRefusesAutomaticKeys lets the drift check report a domain that was
// set back to making its own keys.
func TestDomainReadbackRefusesAutomaticKeys(t *testing.T) {
	domain := planObjects(t)["Domain"].Value["domain"].(map[string]any)
	want := map[string]any{"dkimManagement": domain["dkimManagement"]}
	for stored, valid := range map[string]bool{
		`{"dkimManagement":{"@type":"Manual"}}`:                                         true,
		`{"dkimManagement":{"@type":"Automatic","algorithms":{"Dkim1RsaSha256":true}}}`: false,
		`{"dkimManagement":null}`:                                                       false,
		`{"dnsManagement":{"@type":"Manual"}}`:                                          false,
	} {
		var actual any
		if err := json.Unmarshal([]byte(stored), &actual); err != nil {
			t.Fatal(err)
		}
		if policyMatches(want, actual, "") != valid {
			t.Fatalf("readback of %s: accepted %v", stored, !valid)
		}
	}
}
