package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestPairedFixtureBootstrapRetirementIsScopedAndVerified(t *testing.T) {
	for _, fault := range []string{"", "different machine", "wrong organization", "non-authoritative refusal"} {
		t.Run(fault, func(t *testing.T) {
			var removals atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path != "/.well-known/openid-configuration" && req.Header.Get("Authorization") != "Bearer fictional-bootstrap" {
					t.Error("unexpected fixture token")
				}
				var result object
				switch req.URL.Path {
				case "/.well-known/openid-configuration":
					result = object{"issuer": "https://accounts-restore.portal-recovery-5678.svc.cluster.local"}
				case pairedFixtureOrganizationPath:
					result = object{"org": object{"id": "89672", "name": "Paired restore fixture 5678"}}
				case pairedFixtureBootstrapActor:
					if removals.Load() > 0 {
						if fault == "non-authoritative refusal" {
							w.WriteHeader(http.StatusForbidden)
						} else {
							w.WriteHeader(http.StatusUnauthorized)
						}
						return
					}
					org, name := "89672", "Fixture bootstrap"
					if fault == "different machine" {
						name = "Fixture control"
					}
					if fault == "wrong organization" {
						org = "99999"
					}
					result = object{"user": object{"id": "12345", "userName": "fixture-bootstrap",
						"machine": object{"name": name}, "details": object{"resourceOwner": org}}}
				case "/v2/users/12345":
					if req.Method != http.MethodDelete {
						t.Error("unexpected retirement operation")
					}
					removals.Add(1)
					result = object{}
				default:
					t.Errorf("unexpected path %s", req.URL.Path)
				}
				if err := json.NewEncoder(w).Encode(result); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			provider := pairedFixtureProvider{client: server.Client(), endpoint: server.URL, issuer: "https://accounts-restore.portal-recovery-5678.svc.cluster.local", token: "fictional-bootstrap"}
			err := provider.retireBootstrap(t.Context(), "5678")
			if (err == nil) != (fault == "") {
				t.Fatal("retirement did not distinguish native credential refusal from a scope or verification failure")
			}
			expected := int32(0)
			if fault == "" || fault == "non-authoritative refusal" {
				expected = 1
			}
			if removals.Load() != expected {
				t.Fatalf("retirement must remove only the exact machine once, got %d calls", removals.Load())
			}
		})
	}
}
