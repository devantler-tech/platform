package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestPairedFixtureGuardAddressAllowsOnlyTheOwnedPrivateEndpoint(t *testing.T) {
	const service = "172.20.1.23"
	raw, err := pairedFixtureGuardDenylist(service)
	if err != nil {
		t.Fatal(err)
	}
	entries := strings.Split(raw, ",")
	if !slices.Contains(entries, "localhost") {
		t.Fatal("the native localhost restriction was lost")
	}
	denied := func(s string) bool {
		ip := netip.MustParseAddr(s)
		for _, entry := range entries {
			prefix, parseErr := netip.ParsePrefix(entry)
			if parseErr == nil && prefix.Contains(ip) {
				return true
			}
		}
		return false
	}
	if denied(service) {
		t.Fatal("the reserved service was unreachable")
	}
	for _, address := range []string{"172.20.1.22", "172.20.1.24", "172.16.0.0", "172.31.255.255", "10.0.0.1",
		"192.168.3.4", "127.0.0.1", "169.254.169.254", "100.64.0.1", "0.0.0.0", "198.18.0.1", "::", "::1", "fd00::1", "fe80::a"} {
		if !denied(address) {
			t.Errorf("the fixture unexpectedly opened %s", address)
		}
	}
	for _, address := range []string{"192.0.2.1", "127.0.0.1", "169.254.2.3", "::ffff:172.20.1.23", "172.20.1.0/24", "172.20.1.23,172.20.1.24"} {
		if _, err := pairedFixtureGuardDenylist(address); err == nil {
			t.Errorf("accepted a non-private or noncanonical service address %s", address)
		}
	}
}

func TestPairedFixtureGuardUsesSeparateFictionalAuthorities(t *testing.T) {
	const issuer = "https://accounts-restore.portal-recovery-5678.svc.cluster.local"
	const callback = "https://guard-restore.portal-recovery-5678.svc.cluster.local/check"
	for _, scenario := range []string{"qualified", "wrong bootstrap actor", "writer can read instance actions"} {
		t.Run(scenario, func(t *testing.T) {
			roles := map[string][]any{}
			executions := map[string]bool{}
			var eligible bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var input object
				if r.Method == http.MethodPost || r.Method == http.MethodPut {
					if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
						t.Error("invalid provider request body")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
				}
				if r.Method != http.MethodGet && !eligible {
					t.Error("the provider was changed before the temporary actor matched")
				}
				result := object{}
				switch r.Method + " " + r.URL.Path {
				case "GET /.well-known/openid-configuration":
					result["issuer"] = issuer
				case "GET /admin/v1/orgs/default":
					result["org"] = object{"id": "89672", "name": "Paired restore fixture 5678"}
				case "GET /auth/v1/users/me":
					name := "fixture-bootstrap"
					if scenario == "wrong bootstrap actor" {
						name = "other-actor"
					}
					eligible = name == "fixture-bootstrap"
					result["user"] = object{"id": "12345", "userName": name,
						"machine": object{"name": "Fixture bootstrap"}, "details": object{"resourceOwner": "89672"}}
				case "POST /v2/actions/targets":
					if str(input, "endpoint") != callback || value(input, "restWebhook", "interruptOnError") != true {
						t.Error("callback destination or fail-closed behavior was changed")
					}
					result = object{"id": "56789", "signingKey": "fictional-signing-key"}
				case "POST /management/v1/users/machine":
					switch str(input, "userName") {
					case "fixture-removal-reader":
						result["userId"] = "65432"
					case "fixture-removal-writer":
						result["userId"] = "65433"
					default:
						t.Error("unexpected machine identity")
					}
				case "POST /admin/v1/members", "POST /management/v1/orgs/me/members":
					roles[r.URL.Path+"/"+str(input, "userId")], _ = input["roles"].([]any)
				case "POST /management/v1/users/65432/pats":
					result["token"] = "fixture-reader-token-1"
				case "POST /management/v1/users/65433/pats":
					result["token"] = "fixture-writer-token-2"
				case "GET /v2/users/48326":
					if r.Header.Get("Authorization") != "Bearer fixture-writer-token-2" || r.Header.Get("x-zitadel-orgid") != "89672" {
						t.Error("the writer was not restricted to its fictional organization")
					}
					result["user"] = object{"userId": "48326", "details": object{"resourceOwner": "89672"}}
				case "GET /v2/actions/targets/56789":
					if r.Header.Get("Authorization") != "Bearer fixture-writer-token-2" {
						t.Error("the authority check did not use the narrower writer")
					}
					if scenario != "writer can read instance actions" {
						w.WriteHeader(http.StatusForbidden)
						return
					}
				case "PUT /v2/actions/executions":
					method := str(input, "condition", "request", "method")
					targets, _ := input["targets"].([]any)
					if !strings.HasPrefix(method, "/zitadel.") || executions[method] || !slices.Equal(targets, []any{"56789"}) {
						t.Errorf("unexpected execution registration %q", method)
					}
					executions[method] = true
				default:
					t.Errorf("unexpected provider request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if err := json.NewEncoder(w).Encode(result); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			provider := pairedFixtureProvider{client: server.Client(), endpoint: server.URL, issuer: issuer, token: "fixture-bootstrap-token"}
			guard, err := provider.provisionGrantGuard(t.Context(), "5678", "56781", "89672", "48326")
			if scenario != "qualified" {
				if err == nil || len(executions) != 0 {
					t.Fatal("an unqualified fixture installed request executions")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if guard.Reader.ReaderToken != "fixture-reader-token-1" || guard.Writer.Token != "fixture-writer-token-2" ||
				guard.Reader.Organization != "89672" || guard.Writer.ControlID != "48326" || guard.Reader.Instance != "56781" ||
				guard.Reader.Registration.Endpoint != callback || guard.Reader.Registration.TargetID != "56789" {
				t.Fatal("credential projections were combined or bound to the wrong fixture")
			}
			if !reflect.DeepEqual(roles, map[string][]any{
				"/admin/v1/members/65432": {"IAM_OWNER_VIEWER"}, "/management/v1/orgs/me/members/65433": {"ORG_USER_MANAGER"},
			}) {
				t.Fatalf("unexpected roles: %v", roles)
			}
			if len(executions) != 30 || !executions["/zitadel.user.v2.UserService/CreateUser"] ||
				!executions["/zitadel.admin.v1.AdminService/ImportData"] {
				t.Fatal("the complete signed method set was not registered")
			}
		})
	}
}
