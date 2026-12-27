package emailcredentials_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

const bookkeeperMailboxRecord = "secret/data/apps/bookkeeper/dev-mailbox"
const bookkeeperSeedRole = "bookkeeper-sandbox-mail-seed"
const bookkeeperReceipt = `{
	"accountId":"sf3","credentialId":"ap2","description":"Managed Bookkeeper sandbox connection ABCDEFGHIJKLMNOPQRSTUVWXYZ",
	"origin":"https://stalwart.platform.devantler.tech","password":"app_fictional_secret",
	"username":"bookkeeper-sandbox@devantler.tech","verified":true
}`

func TestBookkeeperMailboxSeedRoleCanOnlyCreateAndReadItsOwnRecord(t *testing.T) {
	policy, role := readerPolicyAndRole(t, bookkeeperSeedRole, bookkeeperSeedRole)
	want := `
		path "secret/data/apps/bookkeeper/dev-mailbox" {
			capabilities = ["create", "read"]
		}
		path "auth/token/revoke-self" {
			capabilities = ["update"]
		}
	`
	if !reflect.DeepEqual(strings.Fields(policy), strings.Fields(want)) {
		t.Fatal("the sandbox publisher must have access to only its own record and session")
	}
	wantRole := map[string]any{
		"backend": "kubernetes", "roleName": bookkeeperSeedRole, "audience": "vault",
		"boundServiceAccountNames": []any{bookkeeperSeedRole}, "boundServiceAccountNamespaces": []any{"private-mail"},
		"tokenPolicies": []any{bookkeeperSeedRole}, "tokenNoDefaultPolicy": true,
		"tokenTtl": 600, "tokenMaxTtl": 600,
	}
	if !reflect.DeepEqual(role, wantRole) {
		t.Fatal("the sandbox publisher must use a short-lived token bound to the mail workload")
	}
}

func verifyBookkeeperSandboxMailboxPolicies(t *testing.T, baseURL string, client *http.Client) {
	t.Helper()
	request := nativePolicyRequester(t, baseURL, client)
	tokenFor := func(policyName, roleName string) string {
		t.Helper()
		policy, _ := readerPolicyAndRole(t, policyName, roleName)
		status, _ := request(syntheticToken, http.MethodPut, "sys/policies/acl/"+policyName,
			map[string]string{"policy": policy})
		if status != http.StatusNoContent {
			t.Fatal("the isolated OpenBao rejected a Bookkeeper policy")
		}
		status, result := request(syntheticToken, http.MethodPost, "auth/token/create",
			map[string]any{"policies": []string{policyName}, "no_default_policy": true, "ttl": "5m"})
		auth, _ := result["auth"].(map[string]any)
		token, _ := auth["client_token"].(string)
		if status != http.StatusOK || token == "" {
			t.Fatal("the isolated OpenBao could not issue a scoped credential")
		}
		return token
	}
	publisher := tokenFor(bookkeeperSeedRole, bookkeeperSeedRole)
	reader := tokenFor("app-bookkeeper-dev-readonly", "bookkeeper-dev")
	fields := map[string]string{
		"mail-user": "bookkeeper-sandbox@devantler.tech", "mail-password": "app_synthetic_password", "since": "2026-01-03",
	}
	status, _ := request(publisher, http.MethodPost, bookkeeperMailboxRecord,
		map[string]any{"options": map[string]int{"cas": 0}, "data": fields})
	if status != http.StatusOK {
		t.Fatal("the scoped publisher could not create the synthetic record")
	}
	for _, token := range []string{publisher, reader} {
		status, result := request(token, http.MethodGet, bookkeeperMailboxRecord, nil)
		current, _ := result["data"].(map[string]any)
		metadata, _ := current["metadata"].(map[string]any)
		data, _ := current["data"].(map[string]any)
		if status != http.StatusOK || metadata["version"] != float64(1) ||
			data["mail-user"] != fields["mail-user"] || data["mail-password"] != fields["mail-password"] ||
			data["since"] != fields["since"] || len(data) != len(fields) {
			t.Fatal("a scoped read did not return the exact first version")
		}
	}
	for _, tc := range []struct{ token, method, path string }{
		{publisher, http.MethodPost, bookkeeperMailboxRecord},
		{publisher, http.MethodDelete, bookkeeperMailboxRecord},
		{publisher, http.MethodGet, "secret/data/apps/bookkeeper/dev"},
		{publisher, http.MethodPost, "secret/data/apps/bookkeeper/dev"},
		{publisher, http.MethodGet, "secret/data/apps/bookkeeper/prod"},
		{reader, http.MethodPost, bookkeeperMailboxRecord},
		{reader, http.MethodGet, "secret/data/apps/bookkeeper/prod"},
	} {
		status, _ := request(tc.token, tc.method, tc.path, map[string]any{"data": fields})
		if status != http.StatusForbidden {
			t.Fatalf("the isolated OpenBao granted an out-of-scope %s operation", tc.method)
		}
	}
}

func TestBookkeeperMailboxSeed(t *testing.T) {
	const fixtureStart = "2026-01-03"
	expected := map[string]string{
		"mail-user": "bookkeeper-sandbox@devantler.tech", "mail-password": "app_fictional_secret", "since": fixtureStart,
	}
	retained := map[string]string{
		"mail-user": expected["mail-user"], "mail-password": "app_existing_secret", "since": fixtureStart,
	}
	for _, tc := range []struct {
		name        string
		receipt     string
		since       string
		existing    map[string]string
		competing   bool
		lostReply   bool
		wantWrites  int32
		wantContact bool
		wantPass    bool
	}{
		{name: "publish and verify", receipt: bookkeeperReceipt, wantWrites: 1, wantContact: true, wantPass: true},
		{name: "read back after a lost reply", receipt: bookkeeperReceipt, lostReply: true, wantWrites: 1, wantContact: true, wantPass: true},
		{name: "repeat the same enrollment", receipt: bookkeeperReceipt, existing: expected, wantContact: true, wantPass: true},
		{name: "preserve a different credential", receipt: bookkeeperReceipt, existing: retained, wantContact: true},
		{name: "preserve the winner of a create race", receipt: bookkeeperReceipt, competing: true, wantWrites: 1, wantContact: true},
		{name: "refuse an unverified receipt", receipt: strings.Replace(bookkeeperReceipt, "true", "false", 1)},
		{name: "refuse a different account name", receipt: strings.Replace(bookkeeperReceipt, "bookkeeper-sandbox@", "another@", 1)},
		{name: "refuse a different origin", receipt: strings.Replace(bookkeeperReceipt, "stalwart.platform.devantler.tech", "elsewhere.example.test", 1)},
		{name: "refuse a malformed password", receipt: strings.Replace(bookkeeperReceipt, "app_fictional_secret", "app_fictional_secret\\n", 1)},
		{name: "refuse an invalid fixture date", receipt: bookkeeperReceipt, since: "2026-02-31"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			jwt, receipt := filepath.Join(dir, "jwt"), filepath.Join(dir, "verified.json")
			for path, content := range map[string]string{jwt: "fictional-jwt", receipt: tc.receipt} {
				if err := os.WriteFile(path, []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			var writes atomic.Int32
			var authenticated, revoked atomic.Bool
			var stored atomic.Value
			stored.Store(tc.existing)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/auth/kubernetes/login" && r.Method == http.MethodPost {
					var login map[string]string
					if json.NewDecoder(r.Body).Decode(&login) != nil ||
						!reflect.DeepEqual(login, map[string]string{"role": bookkeeperSeedRole, "jwt": "fictional-jwt"}) {
						t.Error("the publisher used an unexpected login identity")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					authenticated.Store(true)
					_, _ = w.Write([]byte(`{"auth":{"client_token":"fictional-token"}}`))
					return
				}
				if r.Header.Get("X-Vault-Token") != "fictional-token" {
					t.Error("the publisher used an unauthenticated request")
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				switch {
				case r.URL.Path == "/v1/auth/token/revoke-self" && r.Method == http.MethodPost:
					revoked.Store(true)
					w.WriteHeader(http.StatusNoContent)
				case r.URL.Path == "/v1/"+bookkeeperMailboxRecord && r.Method == http.MethodGet:
					fields := stored.Load().(map[string]string)
					if fields == nil {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"data": fields}})
				case r.URL.Path == "/v1/"+bookkeeperMailboxRecord && r.Method == http.MethodPost:
					writes.Add(1)
					var req struct {
						Options map[string]int
						Data    map[string]string
					}
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil ||
						!reflect.DeepEqual(req.Options, map[string]int{"cas": 0}) || !reflect.DeepEqual(req.Data, expected) {
						t.Error("the publisher must create only the exact sandbox mailbox record")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if tc.competing {
						stored.Store(retained)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					stored.Store(req.Data)
					if tc.lostReply {
						conn, _, err := http.NewResponseController(w).Hijack()
						if err != nil {
							t.Error("could not simulate a lost response")
							return
						}
						_ = conn.Close()
						return
					}
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Error("the publisher reached an endpoint outside its scope")
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			since := tc.since
			if since == "" {
				since = fixtureStart
			}
			output, err := exec.Command("bash", filepath.Join(repositoryRoot(), "scripts/seed-bookkeeper-sandbox-mail/publish.sh"),
				server.URL, jwt, receipt, since, dir).CombinedOutput()
			if (err == nil) != tc.wantPass || writes.Load() != tc.wantWrites ||
				strings.Contains(string(output), "app_fictional_secret") || strings.Contains(string(output), "fictional-token") {
				t.Fatalf("unexpected result, writes=%d error=%v", writes.Load(), err)
			}
			if authenticated.Load() != tc.wantContact || revoked.Load() != tc.wantContact {
				t.Fatal("publisher did not follow its bounded login and revocation path")
			}
			if tc.wantPass && !reflect.DeepEqual(stored.Load(), expected) {
				t.Fatal("the verified credential does not match the permitted projection")
			}
			if tc.competing || tc.existing != nil && !tc.wantPass {
				if !reflect.DeepEqual(stored.Load(), retained) {
					t.Fatal("a conflicting credential was replaced")
				}
			}
		})
	}
}
