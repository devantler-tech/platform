package emailcredentials_test

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const roleExternalNamePrefix = "auth/kubernetes/role/"

// crossplaneRole is one Kubernetes sign-in role that Crossplane manages.
type crossplaneRole struct {
	ServiceAccounts []string
	Namespaces      []string
	Policies        []string
}

// crossplaneOpenBao reads what Crossplane manages in OpenBao (platform#7304):
// each Policy and each Kubernetes AuthBackendRole in a file that the openbao
// apps kustomization deploys. Policies are keyed by name, roles by role name.
// A resource whose names disagree is an error, because its external name is
// what adopts the policy or role the Job wrote.
func crossplaneOpenBao(t *testing.T) (map[string]string, map[string]crossplaneRole) {
	t.Helper()
	dir := filepath.Join(repositoryRoot(), "k8s/providers/hetzner/apps/openbao")
	raw, err := os.ReadFile(filepath.Join(dir, "kustomization.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var kustomization struct {
		Resources []string `yaml:"resources"`
	}
	if err := yaml.Unmarshal(raw, &kustomization); err != nil {
		t.Fatal(err)
	}
	policies := map[string]string{}
	roles := map[string]crossplaneRole{}
	for _, resource := range kustomization.Resources {
		data, err := os.ReadFile(filepath.Join(dir, resource))
		if err != nil {
			t.Fatal(err)
		}
		decoder := yaml.NewDecoder(bytes.NewReader(data))
		for {
			var document struct {
				APIVersion string `yaml:"apiVersion"`
				Kind       string `yaml:"kind"`
				Metadata   struct {
					Name        string            `yaml:"name"`
					Annotations map[string]string `yaml:"annotations"`
				} `yaml:"metadata"`
				Spec struct {
					ManagementPolicies []string `yaml:"managementPolicies"`
					ForProvider        struct {
						Name                          string   `yaml:"name"`
						Policy                        string   `yaml:"policy"`
						Backend                       string   `yaml:"backend"`
						RoleName                      string   `yaml:"roleName"`
						BoundServiceAccountNames      []string `yaml:"boundServiceAccountNames"`
						BoundServiceAccountNamespaces []string `yaml:"boundServiceAccountNamespaces"`
						TokenPolicies                 []string `yaml:"tokenPolicies"`
					} `yaml:"forProvider"`
				} `yaml:"spec"`
			}
			err := decoder.Decode(&document)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("%s: %v", resource, err)
			}
			name := document.Metadata.Name
			externalName := document.Metadata.Annotations["crossplane.io/external-name"]
			switch {
			case document.Kind == "Policy" && strings.HasPrefix(document.APIVersion, "vault.vault.m.upbound.io/"):
				if document.Spec.ForProvider.Name != name || externalName != name {
					t.Fatalf("%s: Policy %s must use its own name as forProvider.name and as its external name", resource, name)
				}
				if _, twice := policies[name]; twice {
					t.Fatalf("Policy %s is declared twice", name)
				}
				policies[name] = document.Spec.ForProvider.Policy
			case document.Kind == "AuthBackendRole" && strings.HasPrefix(document.APIVersion, "kubernetes.vault.m.upbound.io/"):
				forProvider := document.Spec.ForProvider
				if forProvider.RoleName != name || externalName != roleExternalNamePrefix+name || forProvider.Backend != "kubernetes" {
					t.Fatalf("%s: AuthBackendRole %s must use its own name as roleName, the kubernetes backend, and %s%s as its external name", resource, name, roleExternalNamePrefix, name)
				}
				if slices.Contains(document.Spec.ManagementPolicies, "Delete") || slices.Contains(document.Spec.ManagementPolicies, "*") {
					t.Fatalf("%s: AuthBackendRole %s must leave Delete out of its management policies", resource, name)
				}
				if _, twice := roles[name]; twice {
					t.Fatalf("AuthBackendRole %s is declared twice", name)
				}
				roles[name] = crossplaneRole{
					ServiceAccounts: forProvider.BoundServiceAccountNames,
					Namespaces:      forProvider.BoundServiceAccountNamespaces,
					Policies:        forProvider.TokenPolicies,
				}
			}
		}
	}
	if len(policies) == 0 {
		t.Fatal("no Crossplane-managed OpenBao policy was read")
	}
	if len(roles) == 0 {
		t.Fatal("no Crossplane-managed Kubernetes sign-in role was read")
	}
	return policies, roles
}

// jobRoleWrites reads the name of every Kubernetes sign-in role the Job writes.
// A role whose name the shell builds from a variable is an error: it could be
// any role, so the scan could not tell which ones the Job owns.
func jobRoleWrites(configuration string) (map[string]bool, error) {
	write := regexp.MustCompile(`(?m)^\s*bao write(?:\s+-\S+)*\s+"?auth/kubernetes/role/([^"\s]+)"?`)
	roles := map[string]bool{}
	for _, match := range write.FindAllStringSubmatch(configuration, -1) {
		if strings.Contains(match[1], "$") {
			return nil, errors.New("the Job writes the role " + match[1] + ", whose name comes from a variable")
		}
		roles[match[1]] = true
	}
	// Counted in command position, so a comment naming the path is not one.
	if written := len(regexp.MustCompile(`(?m)^\s*bao write(?:\s+-\S+)*\s+"?auth/kubernetes/role/`).FindAllString(configuration, -1)); written != len(roles) {
		return nil, errors.New("the Job writes a Kubernetes sign-in role the scan did not read, or one role twice")
	}
	return roles, nil
}

func TestJobRoleWritesReadsEveryRoleAndRefusesVariables(t *testing.T) {
	roles, err := jobRoleWrites("  bao write auth/kubernetes/role/one \\\n    ttl=1h\n" +
		"  bao write auth/kubernetes/role/two - <<'TWO'\n  {}\n  TWO\n" +
		"  bao write -format=json auth/kubernetes/role/three ttl=1h\n" +
		"  # bao write auth/kubernetes/role/comment\n")
	if err != nil {
		t.Fatal(err)
	}
	if !hasExactly(roles, "one", "two", "three") {
		t.Errorf("want roles one, two and three, got %v", roles)
	}
	for name, unreadable := range map[string]string{
		"a role named by a variable": "  bao write \"auth/kubernetes/role/app-$env\" - <<ROLE\n  ROLE\n",
		"a role written twice":       "  bao write auth/kubernetes/role/one ttl=1h\n  bao write auth/kubernetes/role/one ttl=2h\n",
	} {
		if _, err := jobRoleWrites(unreadable); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func hasExactly(got map[string]bool, want ...string) bool {
	if len(got) != len(want) {
		return false
	}
	for _, name := range want {
		if !got[name] {
			return false
		}
	}
	return true
}

// The provider's token may change exactly the policies and sign-in roles
// Crossplane manages: each policy by name under both API paths, each role by
// name, and nothing else, so it can never rewrite its own grant or the roles
// that sign in ESO and Crossplane. A policy or role missing from the grant
// would never sync. The Job no longer writes any of them, so each has one
// writer.
func TestCrossplaneMayChangeExactlyTheManagedPoliciesAndRoles(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repositoryRoot(), "k8s/bases/infrastructure/openbao/config/job.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	grants, err := policyGrants(string(data))
	if err != nil {
		t.Fatal(err)
	}
	jobRoles, err := jobRoleWrites(string(data))
	if err != nil {
		t.Fatal(err)
	}
	managed, roles := crossplaneOpenBao(t)

	var want []string
	for name := range managed {
		want = append(want, "sys/policy/"+name, "sys/policies/acl/"+name)
	}
	for name := range roles {
		want = append(want, roleExternalNamePrefix+name)
	}
	var got []string
	writtenByJob := map[string]bool{}
	for found := range grants {
		writtenByJob[found.policy] = true
		if found.policy == "openbao-crossplane" {
			got = append(got, found.path)
		}
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("openbao-crossplane must grant exactly the managed policies and roles.\n got: %v\nwant: %v", got, want)
	}

	for name := range managed {
		if writtenByJob[name] {
			t.Errorf("both the Job and Crossplane write policy %s", name)
		}
	}
	for name := range roles {
		if jobRoles[name] {
			t.Errorf("both the Job and Crossplane write role %s", name)
		}
	}
	for _, own := range []string{"openbao-crossplane", "crossplane-token-minter"} {
		if _, ok := managed[own]; ok {
			t.Errorf("Crossplane must not manage %s, the grant its own token comes from", own)
		}
	}
	// ESO signs in with these, and Crossplane gets its token through ESO.
	for _, own := range []string{"external-secrets", "crossplane-token-minter"} {
		if _, ok := roles[own]; ok {
			t.Errorf("Crossplane must not manage role %s, which its own token depends on", own)
		}
		if !jobRoles[own] {
			t.Errorf("the Job must keep writing role %s, which Crossplane's token depends on", own)
		}
	}
	// A managed role may hand out only a policy something writes, never the
	// provider's own grant.
	for name, role := range roles {
		if len(role.ServiceAccounts) == 0 || len(role.Namespaces) == 0 || len(role.Policies) == 0 {
			t.Errorf("role %s must bind a service account and a namespace, and carry a policy", name)
		}
		for _, account := range append(slices.Clone(role.ServiceAccounts), role.Namespaces...) {
			if strings.Contains(account, "*") {
				t.Errorf("role %s must bind exact service accounts and namespaces, not %q", name, account)
			}
		}
		for _, policy := range role.Policies {
			if policy == "openbao-crossplane" || policy == "crossplane-token-minter" {
				t.Errorf("role %s must not carry %s", name, policy)
			}
			if _, ok := managed[policy]; !ok && !writtenByJob[policy] {
				t.Errorf("role %s carries policy %s, which nothing writes", name, policy)
			}
		}
	}
}
