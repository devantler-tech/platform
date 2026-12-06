package emailcredentials_test

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// crossplanePolicies reads, by name, the text of every OpenBao policy that
// Crossplane manages (platform#7304): each Policy in a file that the openbao
// apps kustomization deploys. A Policy whose names disagree is an error,
// because its external name is what adopts the policy the Job wrote.
func crossplanePolicies(t *testing.T) map[string]string {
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
					ForProvider struct {
						Name   string `yaml:"name"`
						Policy string `yaml:"policy"`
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
			if document.Kind != "Policy" || !strings.HasPrefix(document.APIVersion, "vault.vault.m.upbound.io/") {
				continue
			}
			name := document.Metadata.Name
			if document.Spec.ForProvider.Name != name || document.Metadata.Annotations["crossplane.io/external-name"] != name {
				t.Fatalf("%s: Policy %s must use its own name as forProvider.name and as its external name", resource, name)
			}
			if _, twice := policies[name]; twice {
				t.Fatalf("Policy %s is declared twice", name)
			}
			policies[name] = document.Spec.ForProvider.Policy
		}
	}
	if len(policies) == 0 {
		t.Fatal("no Crossplane-managed OpenBao policy was read")
	}
	return policies
}

// The provider's token may change exactly the policies Crossplane manages: each
// by name, under both API paths, and nothing else, so it can never rewrite its
// own grant. A policy missing from the grant would never sync. The Job no
// longer writes any of them, so each policy has one writer.
func TestCrossplaneMayChangeExactlyTheManagedPolicies(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repositoryRoot(), "k8s/bases/infrastructure/openbao/config/job.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	grants, err := policyGrants(string(data))
	if err != nil {
		t.Fatal(err)
	}
	managed := crossplanePolicies(t)

	var want []string
	for name := range managed {
		want = append(want, "sys/policy/"+name, "sys/policies/acl/"+name)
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
		t.Errorf("openbao-crossplane must grant exactly the managed policies.\n got: %v\nwant: %v", got, want)
	}

	for name := range managed {
		if writtenByJob[name] {
			t.Errorf("both the Job and Crossplane write policy %s", name)
		}
	}
	for _, own := range []string{"openbao-crossplane", "crossplane-token-minter"} {
		if _, ok := managed[own]; ok {
			t.Errorf("Crossplane must not manage %s, the grant its own token comes from", own)
		}
	}
}
