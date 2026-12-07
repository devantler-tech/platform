package emailcredentials_test

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The mail server's receiving aliases are read from their single OpenBao
// source (#5481): the policy reads exactly that key, writes nothing, and only
// the shared External Secrets role carries it. The policy is a Crossplane
// resource (monorepo#5328); the role is still written by the vault-config Job.
func TestEmailAliasesPolicyIsAnExactReadOnTheSharedRole(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repositoryRoot(), "k8s/bases/infrastructure/openbao/config/job.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if regexp.MustCompile(`bao policy write infra-email-aliases-readonly\b`).Match(data) {
		t.Fatal("the Job must not write the aliases policy that Crossplane manages")
	}
	var policies []string
	aliasPaths := strings.Count(string(data), "infrastructure/email/aliases")
	for _, document := range openbaoDocuments(t) {
		aliasPaths += strings.Count(document.Spec.ForProvider.Policy, "infrastructure/email/aliases")
		if isKind(document, "vault", "Policy") && document.Metadata.Name == "infra-email-aliases-readonly" {
			policies = append(policies, document.Spec.ForProvider.Policy)
		}
		if isKind(document, "kubernetes", "AuthBackendRole") && slices.Contains(document.Spec.ForProvider.TokenPolicies, "infra-email-aliases-readonly") {
			t.Fatalf("only the shared External Secrets role may carry the aliases reader, not %s", document.Metadata.Name)
		}
	}
	if len(policies) != 1 {
		t.Fatalf("expected one aliases policy, found %d", len(policies))
	}
	var lines []string
	for _, line := range strings.Split(policies[0], "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	want := []string{`path "secret/data/infrastructure/email/aliases" {`, `capabilities = ["read"]`, `}`}
	if !reflect.DeepEqual(lines, want) {
		t.Fatalf("aliases policy must read exactly the alias key; got %q", lines)
	}
	holders := 0
	for _, role := range regexp.MustCompile(`(?m)\s+policies=([^ \\\n]+)`).FindAllSubmatch(data, -1) {
		for _, policy := range strings.Split(string(role[1]), ",") {
			if policy == "infra-email-aliases-readonly" {
				holders++
			}
		}
	}
	shared := regexp.MustCompile(`(?m)bao write auth/kubernetes/role/external-secrets \\\n(?:.*\\\n)*?\s+policies=([^ \\\n]+)`).FindSubmatch(data)
	if len(shared) != 2 || !strings.Contains(","+string(shared[1])+",", ",infra-email-aliases-readonly,") || holders != 1 {
		t.Fatal("only the shared External Secrets role may carry the aliases reader")
	}
	if aliasPaths != 1 {
		t.Fatalf("the aliases path must appear in exactly one policy, found %d", aliasPaths)
	}
}
