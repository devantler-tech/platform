package emailcredentials_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func emailStoragePolicy(t *testing.T) (string, map[string]any) {
	t.Helper()
	return readerPolicyAndRole(t, "infra-email-storage-readonly", "email-storage")
}

// readerPolicyAndRole reads a reader's OpenBao policy and the
// forProvider of its Kubernetes sign-in role. Both are Crossplane resources
// that Flux deploys from the OpenBao bundles (monorepo#5328).
func readerPolicyAndRole(t *testing.T, policyName, roleName string) (string, map[string]any) {
	t.Helper()
	var policy, roleFile string
	for _, document := range openbaoDocuments(t) {
		switch {
		case isKind(document, "vault", "Policy") && document.Metadata.Name == policyName:
			if policy != "" {
				t.Fatalf("Policy %s is declared twice", policyName)
			}
			policy = document.Spec.ForProvider.Policy
		case isKind(document, "kubernetes", "AuthBackendRole") && document.Metadata.Name == roleName:
			if roleFile != "" {
				t.Fatalf("AuthBackendRole %s is declared twice", roleName)
			}
			roleFile = document.resource
		}
	}
	if policy == "" || roleFile == "" {
		t.Fatal("declared reader policy or role is missing")
	}
	data, err := os.ReadFile(roleFile)
	if err != nil {
		t.Fatal(err)
	}
	var role struct {
		Spec struct {
			ForProvider map[string]any `yaml:"forProvider"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal(data, &role); err != nil || role.Spec.ForProvider == nil {
		t.Fatal("declared reader role cannot be read")
	}
	return policy, role.Spec.ForProvider
}

// The hourly drift check and the program that answers mail each read one record of their own.
func TestEmailJobRolesReadOnlyOneRecord(t *testing.T) {
	for _, job := range []struct{ policy, role, record, serviceAccount string }{
		{"infra-email-drift-readonly", "email-drift-check", "drift-check", "private-mail-drift-check"},
		{"infra-email-replies-readonly", "email-replies", "replies", "mail-replies"},
	} {
		t.Run(job.role, func(t *testing.T) { emailJobReadsOneRecord(t, job.policy, job.role, job.record, job.serviceAccount) })
	}
}

func emailJobReadsOneRecord(t *testing.T, policyName, roleName, record, serviceAccount string) {
	t.Helper()
	policy, role := readerPolicyAndRole(t, policyName, roleName)
	wantPolicy := `
		path "secret/data/infrastructure/email/` + record + `" {
			capabilities = ["read"]
		}
		path "auth/token/lookup-self" {
			capabilities = ["read"]
		}
		path "auth/token/revoke-self" {
			capabilities = ["update"]
		}
	`
	if !reflect.DeepEqual(strings.Fields(policy), strings.Fields(wantPolicy)) {
		t.Fatal("the reader must access only its exact secret and its own session")
	}
	wantRole := map[string]any{
		"backend": "kubernetes", "roleName": roleName,
		"boundServiceAccountNames":      []any{serviceAccount},
		"boundServiceAccountNamespaces": []any{"private-mail"},
		"tokenPolicies":                 []any{policyName},
		"tokenNoDefaultPolicy":          true,
		"tokenTtl":                      3600,
		"tokenMaxTtl":                   3600,
	}
	if !reflect.DeepEqual(role, wantRole) {
		t.Fatal("the reader's role must bind only its namespaced identity and exact policy")
	}
}

func TestEmailStorageRoleHasOneNamespacedReader(t *testing.T) {
	_, role := emailStoragePolicy(t)
	want := map[string]any{
		"backend": "kubernetes", "roleName": "email-storage",
		"boundServiceAccountNames":      []any{"private-mail"},
		"boundServiceAccountNamespaces": []any{"private-mail"},
		"tokenPolicies":                 []any{"infra-email-storage-readonly"},
		"tokenNoDefaultPolicy":          true,
		"tokenTtl":                      3600,
		"tokenMaxTtl":                   3600,
	}
	if !reflect.DeepEqual(role, want) {
		t.Fatal("Email storage role must bind exactly its namespaced identity and sole bounded reader policy")
	}
}

func nativePolicyRequester(t *testing.T, baseURL string, client *http.Client) func(string, string, string, any) (int, map[string]any) {
	t.Helper()
	return func(token, method, path string, payload any) (int, map[string]any) {
		t.Helper()
		var body io.Reader
		if payload != nil {
			encoded, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			body = bytes.NewReader(encoded)
		}
		req, err := http.NewRequest(method, baseURL+"/v1/"+path, body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Vault-Token", token)
		req.Header.Set("Content-Type", "application/json")
		response, err := client.Do(req)
		if err != nil {
			t.Fatal("isolated OpenBao policy request failed")
		}
		defer func() {
			if err := response.Body.Close(); err != nil {
				t.Error("isolated OpenBao policy response could not close")
			}
		}()
		result := map[string]any{}
		if response.StatusCode != http.StatusNoContent {
			if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&result); err != nil {
				t.Fatal("isolated OpenBao policy response was invalid")
			}
		}
		return response.StatusCode, result
	}
}

// verifyEmailStoragePolicy exercises the declared ACL on the same isolated pinned
// OpenBao used by the credential migration test; it never contacts production.
func verifyEmailStoragePolicy(t *testing.T, baseURL string, client *http.Client) {
	t.Helper()
	policy, _ := emailStoragePolicy(t)
	request := nativePolicyRequester(t, baseURL, client)
	status, _ := request(syntheticToken, http.MethodPut, "sys/policies/acl/infra-email-storage-readonly", map[string]any{"policy": policy})
	if status != http.StatusNoContent {
		t.Fatal("declared Email storage ACL was rejected by the pinned server")
	}
	status, _ = request(syntheticToken, http.MethodPost, "secret/data/infrastructure/email/storage", map[string]any{"data": map[string]string{"passphrase": "synthetic-storage-key-only"}})
	if status != http.StatusOK {
		t.Fatal("synthetic storage key could not be seeded")
	}
	status, tokenResult := request(syntheticToken, http.MethodPost, "auth/token/create", map[string]any{"policies": []string{"infra-email-storage-readonly"}, "no_default_policy": true, "ttl": "5m"})
	auth, _ := tokenResult["auth"].(map[string]any)
	token, _ := auth["client_token"].(string)
	if status != http.StatusOK || token == "" {
		t.Fatal("isolated storage reader could not be created")
	}
	status, result := request(token, http.MethodGet, "secret/data/infrastructure/email/storage", nil)
	outer, _ := result["data"].(map[string]any)
	if status != http.StatusOK || !reflect.DeepEqual(outer["data"], map[string]any{"passphrase": "synthetic-storage-key-only"}) {
		t.Fatal("storage reader could not retrieve the exact synthetic service key")
	}
	for _, check := range []struct{ method, path string }{
		{http.MethodPost, "secret/data/infrastructure/email/storage"},
		{http.MethodDelete, "secret/data/infrastructure/email/storage"},
		{http.MethodGet, "secret/data/infrastructure/email/admin"},
		{http.MethodGet, "secret/data/apps/private-mail/admin"},
		{http.MethodGet, "secret/data/infrastructure/email/storage/other"},
		{http.MethodGet, "secret/metadata/infrastructure/email/storage"},
		{"LIST", "secret/metadata/infrastructure/email"},
		{http.MethodGet, "sys/mounts"},
	} {
		status, _ = request(token, check.method, check.path, map[string]any{"data": map[string]string{"passphrase": "must-not-write"}})
		if status != http.StatusForbidden {
			t.Fatalf("storage reader did not refuse %s %s", check.method, strings.TrimPrefix(check.path, "secret/"))
		}
	}
	// External Secrets validates a store by looking up its own token and revokes
	// it when done. The reader has no default policy to grant either.
	status, _ = request(token, http.MethodGet, "auth/token/lookup-self", nil)
	if status != http.StatusOK {
		t.Fatal("storage reader cannot look up its own token, so its store never validates")
	}
	status, _ = request(token, http.MethodPost, "auth/token/revoke-self", nil)
	if status != http.StatusNoContent {
		t.Fatal("storage reader cannot revoke its own token")
	}
}

// TestEmailStoragePolicyLetsItsStoreValidate keeps the two token paths External
// Secrets needs. Without lookup-self the store never validates, the key Secret is
// never created and the encrypted volume cannot mount.
func TestEmailStoragePolicyLetsItsStoreValidate(t *testing.T) {
	policy, _ := emailStoragePolicy(t)
	for path, capability := range map[string]string{"auth/token/lookup-self": "read", "auth/token/revoke-self": "update"} {
		pattern := `(?s)path "` + regexp.QuoteMeta(path) + `" \{\s*capabilities = \["` + capability + `"\]\s*\}`
		if !regexp.MustCompile(pattern).MatchString(policy) {
			t.Fatalf("Email storage policy does not grant %s on %s", capability, path)
		}
	}
}
