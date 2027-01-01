package emailcredentials_test

import (
	"encoding/json"
	"fmt"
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

type grant struct{ policy, path string }

// policyPaths reads the paths one policy grants. OpenBao accepts a policy as
// HCL or as JSON, and the platform writes both. A policy it cannot read in
// full is an error, never a policy without paths.
func policyPaths(name, text string) ([]string, error) {
	text = strings.TrimSpace(text)
	var paths []string
	if strings.HasPrefix(text, "{") {
		var policy struct {
			Path map[string]json.RawMessage `json:"path"`
		}
		if err := json.Unmarshal([]byte(text), &policy); err != nil {
			return nil, fmt.Errorf("policy %s: %w", name, err)
		}
		for path := range policy.Path {
			paths = append(paths, path)
		}
	} else {
		for _, found := range regexp.MustCompile(`(?m)^\s*path\s+"([^"]+)"\s*\{`).FindAllStringSubmatch(text, -1) {
			paths = append(paths, found[1])
		}
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("policy %s was not read", name)
	}
	return paths, nil
}

// policyGrants reads every path of every policy the configuration writes. OpenBao
// accepts a policy as HCL or as JSON, and the configuration holds both. A policy
// it cannot read in full is an error, never a policy without paths.
func policyGrants(configuration string) (map[grant]bool, error) {
	write := regexp.MustCompile(`^\s*bao policy write (\S+) - <<'?([A-Z_]+)'?$`)
	variable := regexp.MustCompile(`\$\{?[A-Za-z_]+\}?`)
	grants := map[grant]bool{}
	lines := strings.Split(configuration, "\n")
	read := 0
	for i := 0; i < len(lines); i++ {
		match := write.FindStringSubmatch(lines[i])
		if match == nil {
			continue
		}
		name, end := strings.Trim(match[1], `"`), match[2]
		var body []string
		closed := false
		for i++; i < len(lines); i++ {
			if strings.TrimSpace(lines[i]) == end {
				closed = true
				break
			}
			body = append(body, lines[i])
		}
		if !closed {
			return nil, fmt.Errorf("policy %s was not read", name)
		}
		paths, err := policyPaths(name, strings.Join(body, "\n"))
		if err != nil {
			return nil, err
		}
		for _, path := range paths {
			// A shell variable can hold any one segment.
			grants[grant{name, variable.ReplaceAllString(path, "+")}] = true
		}
		read++
	}
	// Counted in command position, so a comment naming the command is not one.
	if written := len(regexp.MustCompile(`(?m)^\s*bao policy write\b`).FindAllString(configuration, -1)); written != read {
		return nil, fmt.Errorf("read %d of the %d policies the configuration writes", read, written)
	}
	return grants, nil
}

func TestPolicyGrantsReadsHCLAndJSONAndRefusesWhatItCannotRead(t *testing.T) {
	grants, err := policyGrants("  bao policy write one - <<'POLICY'\n  path \"secret/data/a\" {\n    capabilities = [\"read\"]\n  }\n  POLICY\n" +
		"  bao policy write \"two-$env\" - <<TWO\n  {\"path\": {\"secret/data/b/$env\": {\"capabilities\": [\"read\"]},\n  \"secret/data/c\": {}}}\n  TWO\n")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []grant{{"one", "secret/data/a"}, {"two-$env", "secret/data/b/+"}, {"two-$env", "secret/data/c"}} {
		if !grants[want] {
			t.Errorf("the scan did not see %v", want)
		}
	}
	if len(grants) != 3 {
		t.Errorf("want 3 grants, got %v", grants)
	}
	for name, unreadable := range map[string]string{
		"a policy from a file":   "  bao policy write one /tmp/policy.hcl\n",
		"a policy without paths": "  bao policy write one - <<'POLICY'\n  POLICY\n",
		"broken JSON":            "  bao policy write one - <<'POLICY'\n  {\"path\": \n  POLICY\n",
		"JSON without paths":     "  bao policy write one - <<'POLICY'\n  {\"name\": \"one\"}\n  POLICY\n",
		"an unclosed policy":     "  bao policy write one - <<'POLICY'\n  path \"secret/data/a\" {\n",
	} {
		if _, err := policyGrants(unreadable); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// Workload policies must leave the retired mailbox history and standalone
// portal preview sign-ins inaccessible, including through wildcard paths.
func TestNoWorkloadPolicyReachesRetiredSignIns(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repositoryRoot(), "k8s/bases/infrastructure/openbao/config/job.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	grants, err := policyGrants(string(data))
	if err != nil {
		t.Fatal(err)
	}
	// Crossplane writes the policies and roles that have moved out of the Job.
	managed, roles := crossplaneOpenBao(t)
	for name, text := range managed {
		paths, err := policyPaths(name, text)
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range paths {
			grants[grant{name, path}] = true
		}
	}
	// The maintainer's own sign-in administers every path, and the scan must
	// see the policies it judges, in both forms and from both writers.
	admin := grant{"vault-admin", "*"}
	for _, known := range []grant{
		admin,
		// The Job, in HCL.
		{"infra-oidc-readonly", "secret/data/infrastructure/oidc/*"},
		// Crossplane, in HCL and in JSON.
		{"app-wedding-app", "secret/metadata/apps/wedding-app/*"},
		{"app-business-site-preview-readonly", "secret/data/apps/business-site-dev/numina-sandbox"},
		{"app-bookkeeper-prod-readonly", "secret/data/apps/bookkeeper/prod"},
	} {
		if !grants[known] {
			t.Fatalf("the policy scan did not see %v", known)
		}
	}
	delete(grants, admin)
	for found := range grants {
		for _, key := range []string{
			"infrastructure/apple/icloud",
			"infrastructure/email/history-import",
			"apps/business-site-dev/oidc",
			"apps/business-site-dev/portal-web",
			"apps/business-site-dev/portal-migrator",
			"apps/business-site-dev/portal-db-ca",
		} {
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
	if _, ok := roles["email-history-import"]; ok {
		t.Error("Crossplane must not recreate the role email-history-import")
	}
	if _, ok := roles["business-site-preview-dex"]; ok {
		t.Error("Crossplane must not recreate the standalone preview sign-in role")
	}
	if _, ok := managed["app-business-site-preview-dex-readonly"]; ok {
		t.Error("Crossplane must not recreate the standalone preview sign-in policy")
	}
	for _, retired := range []string{
		"bao delete auth/kubernetes/role/business-site-preview-dex",
		"bao policy delete app-business-site-preview-dex-readonly",
		"bao kv delete -mount=secret apps/business-site-dev/oidc",
		"bao kv metadata delete -mount=secret apps/business-site-dev/portal-migrator",
		"bao kv metadata delete -mount=secret apps/business-site-dev/portal-web",
		"bao kv metadata delete -mount=secret apps/business-site-dev/portal-db-ca",
	} {
		if got := len(regexp.MustCompile(`(?m)^ +`+regexp.QuoteMeta(retired)+`$`).FindAll(data, -1)); got != 1 {
			t.Errorf("the configuration must run %q exactly once, found %d", retired, got)
		}
	}
}
