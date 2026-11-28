package emailcredentials_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// covers reports whether an OpenBao policy path grants on a key: `+` stands for
// one path segment and a trailing `*` for the rest of the path.
func covers(policyPath, key string) bool {
	pattern := strings.ReplaceAll(regexp.QuoteMeta(policyPath), `\+`, `[^/]+`)
	if rest, glob := strings.CutSuffix(pattern, `\*`); glob {
		pattern = rest + `.*`
	}
	return regexp.MustCompile(`^` + pattern + `$`).MatchString(key)
}

func TestCoversFollowsOpenBaoPolicyPaths(t *testing.T) {
	const key = "secret/data/infrastructure/apple/icloud"
	for path, want := range map[string]bool{
		key:                            true,
		"secret/data/infrastructure/*": true,
		"secret/data/+/apple/icloud":   true,
		"*":                            true,
		"secret/data/+/icloud":         false,
		"secret/data/infrastructure":   false,
	} {
		if covers(path, key) != want {
			t.Errorf("covers(%q) must be %v", path, want)
		}
	}
}

// The one-time mailbox history copy was removed (#5481). The two sign-ins it
// read stay in OpenBao until the maintainer deletes them, so no workload's
// policy may reach either one again, by name or through a wildcard, and the
// copy's own role and policy must be dropped from the store.
func TestNoWorkloadPolicyReachesTheRetiredHistoryCopySignIns(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repositoryRoot(), "k8s/bases/infrastructure/vault-config/job.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	type grant struct{ policy, path string }
	grants := map[grant]bool{}
	policy := ""
	writes := regexp.MustCompile(`^\s*bao policy write (\S+)`)
	paths := regexp.MustCompile(`^\s*path\s+"([^"]+)"`)
	for _, line := range strings.Split(string(data), "\n") {
		if match := writes.FindStringSubmatch(line); match != nil {
			policy = match[1]
		}
		if match := paths.FindStringSubmatch(line); match != nil {
			grants[grant{policy, match[1]}] = true
		}
	}
	// The maintainer's own sign-in administers every path, and the scan must
	// see the policies it judges.
	admin := grant{"vault-admin", "*"}
	for _, known := range []grant{admin, {"infra-email-aliases-readonly", "secret/data/infrastructure/email/aliases"}} {
		if !grants[known] {
			t.Fatalf("the policy scan did not see %v", known)
		}
	}
	delete(grants, admin)
	for found := range grants {
		for _, key := range []string{"infrastructure/apple/icloud", "infrastructure/email/history-import"} {
			if covers(found.path, "secret/data/"+key) || covers(found.path, "secret/metadata/"+key) {
				t.Errorf("policy %s reaches the retired sign-in %s through %s", found.policy, key, found.path)
			}
		}
	}

	for _, name := range []string{"auth/kubernetes/role/email-history-import", "infra-icloud-readonly"} {
		if strings.Contains(string(data), "write "+name) {
			t.Errorf("the configuration must not recreate %s", name)
		}
	}
	for _, retired := range []string{"bao delete auth/kubernetes/role/email-history-import", "bao policy delete infra-icloud-readonly"} {
		if got := len(regexp.MustCompile(`(?m)^ +`+regexp.QuoteMeta(retired)+`$`).FindAll(data, -1)); got != 1 {
			t.Errorf("the configuration must run %q exactly once, found %d", retired, got)
		}
	}
}
