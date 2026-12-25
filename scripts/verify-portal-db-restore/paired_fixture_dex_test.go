package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
)

const fixtureDexCallback = "https://dex-restore.portal-recovery-5678.svc.cluster.local/callback"

func TestPairedFixtureDexClientIsRunScoped(t *testing.T) {
	for _, fault := range []string{"", "late projection", "foreign issuer", "foreign organization", "foreign project owner", "foreign redirect", "foreign returned app", "wrong login version"} {
		t.Run(fault, func(t *testing.T) {
			var writes []string
			var appReads atomic.Int32
			handler := func(w http.ResponseWriter, req *http.Request) {
				if fault == "late projection" && req.URL.Path == pairedFixtureReadOIDCApp && appReads.Add(1) == 1 {
					http.Error(w, "not ready", http.StatusNotFound)
					return
				}
				result := fixtureDexProviderResponse(t, req, fault, &writes)
				if err := json.NewEncoder(w).Encode(result); err != nil {
					t.Error(err)
				}
			}
			server := httptest.NewServer(http.HandlerFunc(handler))
			defer server.Close()
			provider := pairedFixtureProvider{client: server.Client(), endpoint: server.URL, issuer: "https://accounts-restore.portal-recovery-5678.svc.cluster.local", token: "fictional-bootstrap"}
			got, err := provider.provisionDexClient(t.Context(), "5678")
			if fault == "" || fault == "late projection" {
				if err != nil || got.ClientID != "54304321" || got.ClientSecret != "fictional-only-client-secret" || got.Redirect != fixtureDexCallback {
					t.Fatal("the native application credential was not bound to the fixture callback")
				}
			} else if err == nil || got.ClientSecret != "" {
				t.Fatal("unbound configuration yielded a fixture credential")
			}
			expectedWrites := []string{pairedFixtureCreateProject, pairedFixtureCreateOIDCApp}
			switch fault {
			case "foreign issuer", "foreign organization":
				expectedWrites = nil
			case "foreign project owner":
				expectedWrites = expectedWrites[:1]
			}
			if !reflect.DeepEqual(writes, expectedWrites) {
				t.Errorf("unexpected writes: %v", writes)
			}
		})
	}
}

func fixtureDexProviderResponse(t *testing.T, req *http.Request, fault string, writes *[]string) object {
	t.Helper()
	switch req.URL.Path {
	case "/.well-known/openid-configuration":
		if req.Header.Get("Authorization") != "" {
			t.Error("public issuer check received a credential")
		}
		issuer := "https://accounts-restore.portal-recovery-5678.svc.cluster.local"
		if fault == "foreign issuer" {
			issuer = "https://accounts.devantler.tech"
		}
		return object{"issuer": issuer}
	case pairedFixtureOrganizationPath:
		org := "Paired restore fixture 5678"
		if fault == "foreign organization" {
			org = "Another organization"
		}
		return object{"org": object{"id": "89672", "name": org}}
	}
	if req.Method != http.MethodPost || req.Header.Get("Connect-Protocol-Version") != "1" ||
		req.Header.Get("x-zitadel-orgid") != "89672" || req.Header.Get("Authorization") != "Bearer fictional-bootstrap" {
		t.Error("native request did not retain the exact organization and protocol")
	}
	var payload object
	if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
		t.Error(err)
	}
	switch req.URL.Path {
	case pairedFixtureCreateProject:
		*writes = append(*writes, req.URL.Path)
		if str(payload, "organizationId") != "89672" || str(payload, "name") != "Paired restore fixture 5678" {
			t.Error("project creation was not scoped to the exact fixture")
		}
		return object{"projectId": "12345"}
	case pairedFixtureReadProject:
		if str(payload, "projectId") != "12345" {
			t.Error("project read did not rebind the returned ID")
		}
		org := "89672"
		if fault == "foreign project owner" {
			org = "99999"
		}
		return object{"project": object{"projectId": "12345", "organizationId": org, "name": "Paired restore fixture 5678", "projectAccessRequired": true}}
	case pairedFixtureCreateOIDCApp:
		*writes = append(*writes, req.URL.Path)
		if str(payload, "projectId") != "12345" || !reflect.DeepEqual(value(payload, "oidcConfiguration", "redirectUris"), []any{fixtureDexCallback}) ||
			value(payload, "oidcConfiguration", "loginVersion", "loginV1") == nil {
			t.Error("application creation did not use the private callback and the production login version")
		}
		return object{"applicationId": "23456", "oidcConfiguration": object{"clientId": "54304321", "clientSecret": "fictional-only-client-secret"}}
	case pairedFixtureReadOIDCApp:
		if str(payload, "applicationId") != "23456" {
			t.Error("application read did not rebind the returned ID")
		}
		appID, callback := "23456", fixtureDexCallback
		loginVersion := object{"loginV1": object{}}
		switch fault {
		case "foreign redirect":
			callback = "https://login.devantler.tech/callback"
		case "foreign returned app":
			appID = "99999"
		case "wrong login version":
			loginVersion = object{"loginV2": object{}}
		}
		return object{"application": object{"applicationId": appID, "projectId": "12345", "name": pairedFixtureDexAppName, "state": "APPLICATION_STATE_ACTIVE", "oidcConfiguration": object{
			"clientId": "54304321", "redirectUris": []any{callback}, "responseTypes": []any{"OIDC_RESPONSE_TYPE_CODE"},
			"grantTypes": []any{"OIDC_GRANT_TYPE_AUTHORIZATION_CODE"}, "loginVersion": loginVersion,
		}}}
	default:
		t.Errorf("unexpected route %s", req.URL.Path)
		return nil
	}
}

func TestPairedFixtureDexCredentialIsPrivateAndExclusive(t *testing.T) {
	root := t.TempDir()
	credential := pairedFixtureDexCredentials{ClientID: "54304321", ClientSecret: "fictional-only-client-secret", Redirect: fixtureDexCallback}
	if err := writePairedFixtureDexCredential(root, func() (pairedFixtureDexCredentials, error) { return credential, nil }); err != nil {
		t.Fatal(err)
	}
	if err := writePairedFixtureDexCredential(root, func() (pairedFixtureDexCredentials, error) {
		t.Fatal("duplicate provisioning was attempted")
		return pairedFixtureDexCredentials{}, nil
	}); err == nil {
		t.Fatal("an existing fixture credential was overwritten")
	}
	path := filepath.Join(root, "paired-fixture-dex.json")
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("the fixture credential lacks private file permissions")
	}
	raw, err := os.ReadFile(path)
	var stored pairedFixtureDexCredentials
	if err != nil || json.Unmarshal(raw, &stored) != nil || stored != credential {
		t.Fatal("the first fixture credential was not retained")
	}
}
