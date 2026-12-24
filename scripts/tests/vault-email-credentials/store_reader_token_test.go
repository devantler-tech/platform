package emailcredentials_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestStoreReadersCanManageTheirOwnToken covers every secret store whose
// OpenBao role drops the default policy. External Secrets validates a store by
// looking up its own token. Without that path the store never becomes Ready,
// and Flux waits for it on every production deploy.
func TestStoreReadersCanManageTheirOwnToken(t *testing.T) {
	policies := map[string]string{}
	for _, document := range openbaoDocuments(t) {
		if isKind(document, "vault", "Policy") {
			policies[document.Metadata.Name] = document.Spec.ForProvider.Policy
		}
	}
	stores := storeRoles(t)
	var checked []string
	for _, document := range openbaoDocuments(t) {
		role := document.Spec.ForProvider
		if !isKind(document, "kubernetes", "AuthBackendRole") || !role.TokenNoDefaultPolicy || !slices.Contains(stores, role.RoleName) {
			continue
		}
		checked = append(checked, role.RoleName)
		for path, capability := range map[string]string{"auth/token/lookup-self": "read", "auth/token/revoke-self": "update"} {
			if !slices.ContainsFunc(role.TokenPolicies, func(name string) bool {
				return grantsCapability(policies[name], path, capability)
			}) {
				t.Errorf("no policy of the store reader %s grants %s on %s", role.RoleName, capability, path)
			}
		}
	}
	for _, reader := range []string{"actual-budget-oidc-reader", "dex-actual-budget-oidc-reader", "business-site-stalwart-calendar", "email-storage"} {
		if !slices.Contains(checked, reader) {
			t.Errorf("the store reader %s was not examined", reader)
		}
	}
}

func TestGrantsCapabilityReadsBothPolicyFormats(t *testing.T) {
	for _, policy := range []string{
		`path "auth/token/lookup-self" { capabilities = ["read"] }`,
		`{"path": {"auth/token/lookup-self": {"capabilities": ["read"]}}}`,
	} {
		if !grantsCapability(policy, "auth/token/lookup-self", "read") {
			t.Errorf("%s grants the read", policy)
		}
		if grantsCapability(policy, "auth/token/lookup-self", "update") || grantsCapability(policy, "auth/token/revoke-self", "read") {
			t.Errorf("%s grants nothing else", policy)
		}
	}
	if grantsCapability("", "auth/token/lookup-self", "read") {
		t.Error("a missing policy grants nothing")
	}
}

// grantsCapability reports whether an OpenBao policy, written as HCL or as JSON,
// lists the capability on exactly this path.
func grantsCapability(policy, path, capability string) bool {
	var parsed struct {
		Path map[string]struct {
			Capabilities []string `json:"capabilities"`
		} `json:"path"`
	}
	if json.Unmarshal([]byte(policy), &parsed) == nil {
		return slices.Contains(parsed.Path[path].Capabilities, capability)
	}
	rule := regexp.MustCompile(`(?m)^\s*path\s+"` + regexp.QuoteMeta(path) + `"\s*\{\s*capabilities\s*=\s*\[([^\]]*)\]`).FindStringSubmatch(policy)
	return rule != nil && strings.Contains(rule[1], `"`+capability+`"`)
}

// storeRoles lists the OpenBao role of every declared secret store.
func storeRoles(t *testing.T) []string {
	t.Helper()
	var roles []string
	err := filepath.WalkDir(filepath.Join(repositoryRoot(), "k8s"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || filepath.Ext(path) != ".yaml" {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil || !bytes.Contains(data, []byte("SecretStore")) {
			return err
		}
		decoder := yaml.NewDecoder(bytes.NewReader(data))
		for {
			var store struct {
				Kind string `yaml:"kind"`
				Spec struct {
					Provider struct {
						Vault struct {
							Auth struct {
								Kubernetes struct {
									Role string `yaml:"role"`
								} `yaml:"kubernetes"`
							} `yaml:"auth"`
						} `yaml:"vault"`
					} `yaml:"provider"`
				} `yaml:"spec"`
			}
			err := decoder.Decode(&store)
			if errors.Is(err, io.EOF) {
				return nil
			}
			var shape *yaml.TypeError
			if errors.As(err, &shape) {
				continue // another document, such as a patch list
			}
			if err != nil {
				return err
			}
			if store.Kind == "SecretStore" || store.Kind == "ClusterSecretStore" {
				roles = append(roles, store.Spec.Provider.Vault.Auth.Kubernetes.Role)
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	return roles
}
