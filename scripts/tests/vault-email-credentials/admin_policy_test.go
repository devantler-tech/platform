package emailcredentials_test

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// `vault-admin` is the maintainer's administration of OpenBao through Dex. It
// is a Crossplane Policy (monorepo#5328) that the openbao kustomization must
// deploy unchanged, and the only policy that grants every path, among the
// policies the Job writes and the ones Crossplane manages, in HCL or JSON.
func TestVaultAdminIsTheOnlyPolicyOnEveryPath(t *testing.T) {
	var admin []string
	for _, document := range openbaoDocuments(t) {
		if isKind(document, "vault", "Policy") && document.Metadata.Name == "vault-admin" {
			admin = append(admin, document.Spec.ForProvider.Policy)
		}
	}
	if len(admin) != 1 {
		t.Fatalf("expected one vault-admin policy, found %d", len(admin))
	}
	want := `
		path "*" {
			capabilities = ["create", "read", "update", "delete", "list", "sudo"]
		}
	`
	if !reflect.DeepEqual(strings.Fields(admin[0]), strings.Fields(want)) {
		t.Fatal("vault-admin must grant every capability on every path, and nothing else")
	}

	data, err := os.ReadFile(filepath.Join(repositoryRoot(), "k8s/bases/infrastructure/openbao/config/job.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	grants, err := policyGrants(string(data))
	if err != nil {
		t.Fatal(err)
	}
	if !grants[grant{"infra-oidc-readonly", "secret/data/infrastructure/oidc/*"}] {
		t.Fatal("the scan did not see the policies the Job writes")
	}
	managed, _ := crossplaneOpenBao(t)
	for name, text := range managed {
		paths, err := policyPaths(name, text)
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range paths {
			grants[grant{name, path}] = true
		}
	}
	if !grants[grant{"vault-admin", "*"}] {
		t.Fatal("the scan did not see vault-admin's path")
	}
	for found := range grants {
		if strings.TrimPrefix(found.path, "/") == "*" && found.policy != "vault-admin" {
			t.Errorf("policy %s must not grant every path", found.policy)
		}
	}
}
