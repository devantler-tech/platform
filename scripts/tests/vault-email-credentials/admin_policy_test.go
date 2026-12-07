package emailcredentials_test

import (
	"reflect"
	"strings"
	"testing"
)

// `vault-admin` is the maintainer's administration of OpenBao through Dex. It
// is a Crossplane Policy (monorepo#5328) that the openbao kustomization must
// deploy unchanged, and the only policy that grants every path.
func TestVaultAdminIsTheOnlyPolicyOnEveryPath(t *testing.T) {
	var admin []string
	for _, document := range openbaoDocuments(t) {
		if !isKind(document, "vault", "Policy") {
			continue
		}
		if document.Metadata.Name == "vault-admin" {
			admin = append(admin, document.Spec.ForProvider.Policy)
		} else if strings.Contains(document.Spec.ForProvider.Policy, `path "*"`) {
			t.Fatalf("policy %s must not grant every path", document.Metadata.Name)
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
}
