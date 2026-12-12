package arcstaging_test

import (
	"encoding/json"
	"errors"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// businessSiteSharedSeedIsDenied checks both exact and wildcard access from
// the shared seed identity.
func businessSiteSharedSeedIsDenied(policy string) error {
	stanzas := regexp.MustCompile(`(?s)path\s+"([^"]*)"\s*\{\s*capabilities\s*=\s*(\[[^\]]+\])\s*\}`).FindAllStringSubmatch(policy, -1)
	if len(stanzas) == 0 || len(stanzas) != strings.Count(policy, "path \"") {
		return errors.New("every seed policy path must parse as one capabilities stanza")
	}
	probes := []string{
		"secret/data/apps/business-site/smtp",
		"secret/data/apps/business-site/other",
		"secret/metadata/apps/business-site/smtp",
		"secret/metadata/apps/business-site/other",
	}
	for _, stanza := range stanzas {
		pattern := regexp.QuoteMeta(stanza[1])
		pattern = strings.ReplaceAll(pattern, `\+`, `[^/]+`)
		if strings.HasSuffix(pattern, `\*`) {
			pattern = strings.TrimSuffix(pattern, `\*`) + `.*`
		}
		matcher := regexp.MustCompile(`^` + pattern + `$`)
		if slices.ContainsFunc(probes, matcher.MatchString) {
			return errors.New("the shared seed identity can reach the business site's prefix: " + stanza[1])
		}
	}
	return nil
}

// The business site's send-only SES credential (platform#5400) reaches
// OpenBao through the protected seed workflow, at one exact key under the
// business site's own prefix, and may send only from its one sender address.
func TestBusinessSiteSenderCredentialIsExactAndSendOnly(t *testing.T) {
	_, seed := captureBaoWrite(t, "bao", "policy", "write", "vault-seed-write")
	if err := businessSiteSharedSeedIsDenied(seed); err != nil {
		t.Fatal(err)
	}
	for name, widened := range map[string]string{
		"apps glob":        `path "secret/data/apps/*" { capabilities = ["read"] }`,
		"secret glob":      `path "secret/*" { capabilities = ["read"] }`,
		"prefix glob":      `path "secret/data/apps/business-site*" { capabilities = ["read"] }`,
		"segment wildcard": `path "secret/metadata/apps/+/smtp" { capabilities = ["read"] }`,
		"other key":        `path "secret/data/apps/business-site/other" { capabilities = ["read"] }`,
		"exact":            `path "secret/data/apps/business-site/smtp" { capabilities = ["create"] }`,
	} {
		if businessSiteSharedSeedIsDenied(seed+"\n"+widened+"\n") == nil {
			t.Fatalf("a %s grant over the business site's prefix was accepted", name)
		}
	}

	// Crossplane writes the seed identity's policy (platform#7304);
	// vault-email-credentials checks that the Job no longer does.
	openbao := readYAML(t, "k8s/providers/hetzner/apps/openbao/kustomization.yaml")
	if !slices.Contains(mailField[[]any](t, openbao, "resources"), any("policy-business-site-smtp-seed.yaml")) {
		t.Fatal("the seed identity's policy must be deployed")
	}
	seedPolicy := readYAML(t, "k8s/providers/hetzner/apps/openbao/policy-business-site-smtp-seed.yaml")
	equal(t, mailField[string](t, seedPolicy, "kind"), "Policy")
	for _, name := range [][]string{
		{"metadata", "name"},
		{"metadata", "annotations", "crossplane.io/external-name"},
		{"spec", "forProvider", "name"},
	} {
		equal(t, mailField[string](t, seedPolicy, name...), "business-site-smtp-seed")
	}
	scopedPolicy := mailField[string](t, seedPolicy, "spec", "forProvider", "policy")
	wantPolicy := `
		path "secret/data/apps/business-site/smtp" { capabilities = ["create", "read"] }
		path "auth/token/revoke-self" { capabilities = ["update"] }
	`
	if !slices.Equal(strings.Fields(scopedPolicy), strings.Fields(wantPolicy)) {
		t.Fatal("the seed identity must only create and read SMTP data and manage its own session")
	}
	// Crossplane writes the seed identity's sign-in role too (monorepo#5328);
	// vault-email-credentials checks that the Job no longer does.
	if !slices.Contains(mailField[[]any](t, openbao, "resources"), any("auth-backend-role-business-site-smtp-seed.yaml")) {
		t.Fatal("the seed identity's role must be deployed")
	}
	seedRole := readYAML(t, "k8s/providers/hetzner/apps/openbao/auth-backend-role-business-site-smtp-seed.yaml")
	equal(t, mailField[string](t, seedRole, "kind"), "AuthBackendRole")
	equal(t, mailField[string](t, seedRole, "metadata", "name"), "business-site-smtp-seed")
	equal(t, mailField[string](t, seedRole, "metadata", "annotations", "crossplane.io/external-name"), "auth/kubernetes/role/business-site-smtp-seed")
	role := mailField[map[string]any](t, seedRole, "spec", "forProvider")
	wantRole := map[string]any{
		"backend":                       "kubernetes",
		"roleName":                      "business-site-smtp-seed",
		"audience":                      "vault",
		"boundServiceAccountNames":      []any{"business-site-smtp-seed"},
		"boundServiceAccountNamespaces": []any{"aws"},
		"tokenPolicies":                 []any{"business-site-smtp-seed"},
		"tokenNoDefaultPolicy":          true,
		"tokenTtl":                      600,
		"tokenMaxTtl":                   600,
	}
	if !reflect.DeepEqual(role, wantRole) {
		t.Fatal("the seed role must bind only its AWS namespaced identity and exact policy")
	}

	aws := readYAML(t, "k8s/bases/infrastructure/tenants/aws/kustomization.yaml")
	resources := mailField[[]any](t, aws, "resources")
	if slices.Contains(resources, any("push-secret-business-site-smtp.yaml")) ||
		!slices.Contains(resources, any("service-account-business-site-smtp-seed.yaml")) {
		t.Fatal("the scoped seed identity must replace the automatic credential writer")
	}
	account := readYAML(t, "k8s/bases/infrastructure/tenants/aws/service-account-business-site-smtp-seed.yaml")
	equal(t, mailField[string](t, account, "metadata", "name"), "business-site-smtp-seed")
	equal(t, mailField[string](t, account, "metadata", "namespace"), "aws")
	equal(t, mailField[bool](t, account, "automountServiceAccountToken"), false)

	key := readYAML(t, "k8s/bases/infrastructure/tenants/aws/access-key-business-site-smtp.yaml")
	equal(t, mailField[string](t, key, "spec", "forProvider", "userRef", "name"), "business-site-smtp")
	equal(t, mailField[string](t, key, "spec", "writeConnectionSecretToRef", "name"), "business-site-smtp-credentials")
	attachment := readYAML(t, "k8s/bases/infrastructure/tenants/aws/user-policy-attachment-business-site-smtp.yaml")
	equal(t, mailField[string](t, attachment, "spec", "forProvider", "userRef", "name"), "business-site-smtp")
	equal(t, mailField[string](t, attachment, "spec", "forProvider", "policyArnRef", "name"), "business-site-smtp-send")
	for _, path := range []string{
		"user-business-site-smtp.yaml",
		"policy-business-site-smtp-send.yaml",
		"user-policy-attachment-business-site-smtp.yaml",
		"access-key-business-site-smtp.yaml",
	} {
		policies := mailField[[]any](t, readYAML(t, "k8s/bases/infrastructure/tenants/aws/"+path), "spec", "managementPolicies")
		if slices.Contains(policies, any("Delete")) || slices.Contains(policies, any("*")) {
			t.Fatalf("%s must not let a prune delete the sender identity", path)
		}
	}

	var document struct {
		Version   string
		Statement []map[string]any
	}
	source := mailField[string](t, readYAML(t, "k8s/bases/infrastructure/tenants/aws/policy-business-site-smtp-send.yaml"), "spec", "forProvider", "policy")
	if err := json.Unmarshal([]byte(source), &document); err != nil {
		t.Fatal(err)
	}
	wantStatement := map[string]any{
		"Sid":      "SendBusinessSiteMail",
		"Effect":   "Allow",
		"Action":   "ses:SendRawEmail",
		"Resource": "arn:aws:ses:eu-central-1:939001610192:identity/devantler.tech",
		"Condition": map[string]any{
			"StringEquals": map[string]any{
				"ses:FromAddress":     "no-reply@devantler.tech",
				"ses:FeedbackAddress": "no-reply@devantler.tech",
			},
		},
	}
	if document.Version != "2012-10-17" || len(document.Statement) != 1 || !reflect.DeepEqual(document.Statement[0], wantStatement) {
		t.Fatal("the business site's SMTP identity must use its one address for both From and the return path")
	}
}
