package emailcredentials_test

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// Four infrastructure readers that nothing read were retired (monorepo#5328).
// The Job deletes each one and writes none of them, no Crossplane resource names
// them, and retired paths stay out of active policies. The Job removes access
// to the Hetzner token mirror before deleting the active copy.
func TestUnusedInfrastructureReadersStayRetired(t *testing.T) {
	root := repositoryRoot()
	data, err := os.ReadFile(filepath.Join(root, "k8s/bases/infrastructure/openbao/config/job.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	job := string(data)

	// Every file the OpenBao bundles list. The managed policies and roles
	// must be among them, or this fails.
	managed, _ := crossplaneOpenBao(t)
	var crossplane strings.Builder
	read := map[string]bool{}
	for _, document := range openbaoDocuments(t) {
		if read[document.resource] {
			continue
		}
		read[document.resource] = true
		content, err := os.ReadFile(document.resource)
		if err != nil {
			t.Fatal(err)
		}
		crossplane.Write(content)
	}

	for _, policy := range []string{
		"infra-monitoring-readonly",
		"infra-hcloud-readonly",
		"infra-tls-readonly",
		"infra-ghcr-readonly",
	} {
		t.Run(policy, func(t *testing.T) {
			deletion := regexp.MustCompile(`(?m)^ +bao policy delete ` + regexp.QuoteMeta(policy) + `$`)
			if !deletion.MatchString(job) {
				t.Fatal("the Job must delete the retired policy")
			}
			if got := strings.Count(job, policy); got != 1 {
				t.Fatalf("only the deletion may name the retired policy in the Job, found %d mentions", got)
			}
			if strings.Contains(crossplane.String(), policy) {
				t.Fatal("no Crossplane resource may name the retired policy")
			}
		})
	}

	// Every path of every policy, those the Job writes and those Crossplane
	// manages, read as OpenBao reads it: `+` for one segment, `*` for the rest.
	grants, err := policyGrants(job)
	if err != nil {
		t.Fatal(err)
	}
	if !grants[grant{"vault-seed-write", "secret/data/infrastructure/backup/*"}] {
		t.Fatal("the scan did not see the seed policy")
	}
	for name, text := range managed {
		paths, err := policyPaths(name, text)
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range paths {
			grants[grant{name, path}] = true
		}
	}
	if !grants[grant{"app-fleetdm-readonly", "secret/data/apps/fleetdm/*"}] {
		t.Fatal("the scan did not see the Crossplane-managed policies")
	}
	for found := range grants {
		// vault-admin grants every path by design, and is the only policy that
		// may (TestVaultAdminIsTheOnlyPolicyOnEveryPath).
		if found.policy == "vault-admin" {
			continue
		}
		for _, key := range []string{
			"secret/data/infrastructure/monitoring/value",
			"secret/metadata/infrastructure/monitoring/value",
			"secret/data/infrastructure/tls/value",
			"secret/metadata/infrastructure/tls/value",
			"secret/data/infrastructure/hcloud/token",
			"secret/metadata/infrastructure/hcloud/token",
			"secret/data/flux/value",
			"secret/metadata/flux/value",
		} {
			if covers(strings.TrimPrefix(found.path, "/"), key) {
				t.Errorf("policy %s reaches the retired %s through %q", found.policy, key, found.path)
			}
		}
		if found.policy == "vault-seed-write" {
			// DNS is written by the operator. The old Git credential area has
			// no writer. Neither belongs to the automated seed policy.
			for _, key := range []string{
				"secret/data/infrastructure/dns/cloudflare",
				"secret/metadata/infrastructure/dns/cloudflare",
				"secret/data/infrastructure/git/value",
				"secret/metadata/infrastructure/git/value",
			} {
				if covers(strings.TrimPrefix(found.path, "/"), key) {
					t.Errorf("the seed policy must not reach %s through %q", key, found.path)
				}
			}
		}
	}

	// The remaining backup seeds still use the shared external-secrets role.
	seed := regexp.MustCompile(`(?ms)^ +bao policy write vault-seed-write - <<'POLICY'\n(.*?)^ +POLICY\n`).FindStringSubmatch(job)
	if len(seed) != 2 {
		t.Fatal("the seed policy is missing")
	}
	for _, path := range []string{"secret/data/infrastructure/backup/*", "secret/metadata/infrastructure/backup/*"} {
		block := regexp.MustCompile(`path "` + regexp.QuoteMeta(path) + `" \{\s*capabilities = \[([^\]]*)\]`).FindStringSubmatch(seed[1])
		if len(block) != 2 {
			t.Fatalf("the seed policy must keep %s for the backup PushSecrets", path)
		}
		for _, capability := range []string{"create", "update", "read"} {
			if !strings.Contains(block[1], `"`+capability+`"`) {
				t.Fatalf("the seed policy must keep %q on %s", capability, path)
			}
		}
	}
	seedEnd := strings.Index(job, seed[0]) + len(seed[0])
	deleteCopy := strings.Index(job, "bao kv delete -mount=secret infrastructure/hcloud/token")
	if deleteCopy < seedEnd {
		t.Fatal("the Job must delete the retired Hetzner copy after updating the seed policy")
	}
	esoRole := regexp.MustCompile(`(?ms)^ +bao write auth/kubernetes/role/external-secrets \\\n(.*?)^ +ttl=1h\n`).FindStringSubmatch(job)
	if len(esoRole) != 2 {
		t.Fatal("the shared external-secrets role is missing")
	}
	bound := regexp.MustCompile(`policies=([^\s]+)`).FindStringSubmatch(esoRole[1])
	if len(bound) != 2 || !slices.Contains(strings.Split(bound[1], ","), "vault-seed-write") {
		t.Fatal("the shared external-secrets role must keep the seed policy")
	}
}
