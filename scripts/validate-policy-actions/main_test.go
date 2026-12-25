package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const (
	boundaryClusterPolicy = "kind: ClusterPolicy\nmetadata: {name: boundary}\nspec:\n"
	boundaryRule          = "  rules:\n  - name: deny\n    "
	enforcedBoundary      = boundaryClusterPolicy + boundaryRule + "validate: {failureAction: Enforce}\n"
	boundaryRuleKey       = "boundary/deny"
)

func checkPolicyFixture(t *testing.T, body, key, action, want string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "policy.yaml"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	err := verify(dir, map[string]string{key: action})
	if want == "" {
		if err != nil {
			t.Fatal(err)
		}
	} else if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("wanted %q, got %v", want, err)
	}
}

func TestActions(t *testing.T) {
	for _, tt := range []struct{ name, body, want string }{
		{"preserved", "validate: {failureAction: Enforce}", ""},
		{"downgrade", "validate: {failureAction: Audit}", "expected Enforce"},
		{"implicit", "validate: {message: deny}", "explicit rule failureAction"},
		{"removed-rule", "mutate: {patchStrategicMerge: {}}", "missing baseline rule"},
		{"extra-rule", "validate: {failureAction: Enforce}\n  - name: extra\n    validate: {failureAction: Enforce}", "unreviewed validation rule"},
		{"invalid", "validate: {failureAction: Unknown}", "explicit rule failureAction"},
		{"namespace-downgrade", "validate: {failureAction: Enforce, failureActionOverrides: [{action: Audit, namespaces: [tenant]}]}", "unreviewed rule failureActionOverrides"},
		{"empty-overrides", "validate: {failureAction: Enforce, failureActionOverrides: []}", "unreviewed rule failureActionOverrides"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := boundaryClusterPolicy + boundaryRule + tt.body + "\n"
			checkPolicyFixture(t, body, boundaryRuleKey, "Enforce", tt.want)
		})
	}
}

func TestRequiredCIWiring(t *testing.T) {
	data, err := os.ReadFile("../../.github/workflows/ci.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		On   map[string]yaml.Node `yaml:"on"`
		Jobs map[string]struct {
			If    string   `yaml:"if"`
			Needs []string `yaml:"needs"`
			Steps []struct {
				If       string            `yaml:"if"`
				Continue bool              `yaml:"continue-on-error"`
				Run      string            `yaml:"run"`
				With     map[string]string `yaml:"with"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	for _, event := range []string{"pull_request", "merge_group"} {
		if _, found := workflow.On[event]; !found {
			t.Fatalf("missing %s trigger", event)
		}
	}
	changes, found := workflow.Jobs["changes"]
	if !found || changes.If != "" {
		t.Fatal("changes must run unconditionally")
	}
	guards, found := workflow.Jobs["validate-repository-guards"]
	if !found || guards.If != "" {
		t.Fatal("repository guards must run unconditionally")
	}
	foundGuard, foundPaths := false, false
	for _, step := range guards.Steps {
		const guardRun = `go test ./scripts/validate-policy-actions
go run ./scripts/validate-policy-actions
policy_render="$(mktemp -d)"
trap 'rm -rf "$policy_render"' EXIT
kubectl kustomize k8s/providers/hetzner/infrastructure > "$policy_render/production.yaml"
go run ./scripts/validate-policy-actions "$policy_render" tests/production-policy-failure-actions.json
`
		if step.Run == guardRun && step.If == "" && !step.Continue {
			foundGuard = true
		}
	}
	for _, step := range changes.Steps {
		filter := step.With["filters"]
		if strings.Contains(filter, "'scripts/validate-policy-actions/**'") && strings.Contains(filter, "'tests/policy-failure-actions.json'") && strings.Contains(filter, "'tests/production-policy-failure-actions.json'") {
			foundPaths = true
		}
	}
	if !foundGuard || !foundPaths {
		t.Fatalf("required guard=%t, manifest path coverage=%t", foundGuard, foundPaths)
	}
	for _, dependency := range workflow.Jobs["ci-required-checks"].Needs {
		if dependency == "validate-repository-guards" {
			return
		}
	}
	t.Fatal("required CI does not wait for the policy action guard")
}

// Kustomize patches can change admission behavior without editing a policy file.
// Exercise the real renderer, so a raw-source-only check cannot stand in for this.
func TestRenderedActions(t *testing.T) {
	for _, downgrade := range []bool{false, true} {
		t.Run(map[bool]string{false: "preserved", true: "patched-downgrade"}[downgrade], func(t *testing.T) {
			dir := t.TempDir()
			policy := "apiVersion: kyverno.io/v1\n" + enforcedBoundary
			config := "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources: [policy.yaml]\n"
			if downgrade {
				config += "patches:\n- target: {kind: ClusterPolicy, name: boundary}\n  patch: |-\n    - op: replace\n      path: /spec/rules/0/validate/failureAction\n      value: Audit\n"
			}
			for name, data := range map[string]string{"policy.yaml": policy, "kustomization.yaml": config} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			rendered, err := exec.Command("kubectl", "kustomize", dir).CombinedOutput()
			if err != nil {
				t.Fatalf("render failed: %v: %s", err, rendered)
			}
			renderFile := filepath.Join(t.TempDir(), "rendered.yaml")
			if err := os.WriteFile(renderFile, rendered, 0600); err != nil {
				t.Fatal(err)
			}
			err = verify(renderFile, map[string]string{boundaryRuleKey: "Enforce"})
			if !downgrade && err != nil {
				t.Fatal(err)
			}
			if downgrade && (err == nil || !strings.Contains(err.Error(), "expected Enforce, found Audit")) {
				t.Fatalf("rendered downgrade was not rejected: %v", err)
			}
		})
	}
}
func TestDeprecatedFields(t *testing.T) {
	for _, field := range []string{"validationFailureAction: Enforce", "validationFailureActionOverrides: []"} {
		body := boundaryClusterPolicy + "  " + field + "\n" + boundaryRule + "validate: {failureAction: Enforce}\n"
		checkPolicyFixture(t, body, boundaryRuleKey, "Enforce", "deprecated policy action")
	}
}
func TestEmptyCensus(t *testing.T) {
	if err := verify(t.TempDir(), map[string]string{boundaryRuleKey: "Enforce"}); err == nil {
		t.Fatal("empty census passed")
	}
}
func TestDuplicateRule(t *testing.T) {
	body := enforcedBoundary + "  - name: deny\n    validate: {failureAction: Enforce}\n"
	checkPolicyFixture(t, body, boundaryRuleKey, "Enforce", "duplicate validation rule")
}

func TestCollectionAndAlias(t *testing.T) {
	const policy = enforcedBoundary
	for _, tt := range []struct{ name, body, want string }{
		{"list", "kind: List\nitems:\n- " + strings.ReplaceAll(strings.TrimSpace(policy), "\n", "\n  ") + "\n", ""},
		{"typed-list", "kind: ClusterPolicyList\nitems:\n- " + strings.ReplaceAll(strings.TrimSpace(policy), "\n", "\n  ") + "\n", ""},
		{"hidden-extra", policy + "---\nkind: List\nitems:\n- kind: ClusterPolicy\n  metadata: {name: extra}\n  spec:\n    rules:\n    - name: deny\n      validate: {failureAction: Audit}\n", "unreviewed validation rule"},
		{"aliased-action", strings.ReplaceAll(strings.Replace(policy, "metadata: {name: boundary}", "metadata: {name: boundary, annotations: {action: &approved Enforce}}", 1), "failureAction: Enforce", "failureAction: *approved"), ""},
		{"cyclic-list", policy + "---\n&cycle\nkind: List\nitems: [*cycle]\n", "cyclic"},
		{"unrelated-patch", policy + "---\n- op: replace\n  path: /metadata/name\n  value: unrelated\n", ""},
		{"unrelated-scalar", policy + "---\nplain configuration\n", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			checkPolicyFixture(t, tt.body, boundaryRuleKey, "Enforce", tt.want)
		})
	}
}

func TestValidatingPolicyActions(t *testing.T) {
	for _, tt := range []struct{ name, actions, baseline, want string }{
		{"audit", "[Audit]", "Audit", ""},
		{"deny-is-enforce", "[Deny]", "Enforce", ""},
		{"downgrade", "[Audit]", "Enforce", "expected Enforce"},
		{"upgrade-unreviewed", "[Deny]", "Audit", "expected Audit"},
		{"warn", "[Warn]", "Audit", "exactly one of [Audit] or [Deny]"},
		{"combined", "[Deny, Audit]", "Enforce", "exactly one of [Audit] or [Deny]"},
		{"empty", "[]", "Audit", "exactly one of [Audit] or [Deny]"},
		{"implicit", "", "Audit", "exactly one of [Audit] or [Deny]"},
		{"scalar", "Audit", "Audit", "exactly one of [Audit] or [Deny]"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := "kind: ValidatingPolicy\nmetadata: {name: boundary}\nspec:\n  validations: []\n"
			if tt.actions != "" {
				body += "  validationActions: " + tt.actions + "\n"
			}
			checkPolicyFixture(t, body, "boundary", tt.baseline, tt.want)
		})
	}
	t.Run("unreviewed", func(t *testing.T) {
		body := "kind: ValidatingPolicy\nmetadata: {name: extra}\nspec: {validationActions: [Audit]}\n"
		checkPolicyFixture(t, body, "other/rule", "Audit", "unreviewed validation policy")
	})
	t.Run("removed", func(t *testing.T) {
		checkPolicyFixture(t, "kind: ConfigMap\n", "boundary", "Audit", "missing baseline rule")
	})
}

func TestValidatingPolicyAdmissionAndList(t *testing.T) {
	for _, tt := range []struct{ name, body, baseline, want string }{
		{"deny-admission-disabled", "kind: ValidatingPolicy\nmetadata: {name: boundary}\nspec: {validationActions: [Deny], evaluation: {admission: {enabled: false}}}\n", "Enforce", "never blocks"},
		{"deny-admission-enabled", "kind: ValidatingPolicy\nmetadata: {name: boundary}\nspec: {validationActions: [Deny], evaluation: {admission: {enabled: true}}}\n", "Enforce", ""},
		{"audit-admission-disabled", "kind: ValidatingPolicy\nmetadata: {name: boundary}\nspec: {validationActions: [Audit], evaluation: {admission: {enabled: false}}}\n", "Audit", ""},
		{"list-reviewed", "kind: ValidatingPolicyList\nitems:\n  - kind: ValidatingPolicy\n    metadata: {name: boundary}\n    spec: {validationActions: [Audit]}\n", "Audit", ""},
		{"list-changed-action", "kind: ValidatingPolicyList\nitems:\n  - kind: ValidatingPolicy\n    metadata: {name: boundary}\n    spec: {validationActions: [Deny]}\n", "Audit", "expected Audit"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			checkPolicyFixture(t, tt.body, "boundary", tt.baseline, tt.want)
		})
	}
}
