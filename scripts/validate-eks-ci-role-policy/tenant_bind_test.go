package main

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type tenantBindRole struct {
	Rules []struct {
		APIGroups     []string `yaml:"apiGroups"`
		Resources     []string `yaml:"resources"`
		Verbs         []string `yaml:"verbs"`
		ResourceNames []string `yaml:"resourceNames"`
	} `yaml:"rules"`
}

const observabilitySuiteCommand = "bash tests/testkube/run-policy-observability.sh"
const pullSecretAdmissionCommand = "bash scripts/tests/test-tenant-kro-pull-secret.sh"

// tenantPullSecretCIContract requires all fixed policy suites and one enforced pull-secret check.
func tenantPullSecretCIContract(wf workflow) error {
	j, ok := wf.Jobs["validate-cluster-policies"]
	needs, valid := j.needsOf()
	if !ok || !valid || !slices.Equal(needs, []string{"changes"}) || errorIsTolerated(j.ContinueOnError) ||
		strings.Join(strings.Fields(j.If), " ") != "github.event_name == 'pull_request' && needs.changes.outputs.k8s == 'true'" {
		return fmt.Errorf("lost selected policy job enforcement")
	}
	matrix, valid := j.Strategy.Matrix.(map[string]any)
	if !valid {
		return fmt.Errorf("lost literal policy matrix routing")
	}
	suites, valid := matrix["suite"].([]any)
	want := map[string]bool{"fixtures": true, "tenant": true, "services": true, "placement": true, "storage": true, "observability": true}
	if !valid || len(matrix) != 1 || len(suites) != len(want) ||
		j.Strategy.FailFast != false || j.Strategy.MaxParallel != 3 {
		return fmt.Errorf("lost complete policy matrix routing")
	}
	for _, item := range suites {
		name, isString := item.(string)
		if !isString || !want[name] {
			return fmt.Errorf("unknown or duplicate policy suite")
		}
		delete(want, name)
	}
	count := 0
	for _, s := range j.Steps {
		shell := s.Shell
		if shell == "" {
			shell = j.Defaults.Run.Shell
		}
		if shell == "" {
			shell = wf.Defaults.Run.Shell
		}
		if s.Run != "" && (errorIsTolerated(s.ContinueOnError) || !shellKeepsErrexit(shell)) {
			return fmt.Errorf("policy suite can hide a failed command")
		}
		if s.Uses == "" && s.If == "matrix.suite == 'observability'" &&
			!errorIsTolerated(s.ContinueOnError) && shellKeepsErrexit(shell) {
			count += canonicalCommandCount(s.Run, observabilitySuiteCommand)
		}
	}
	if count != 1 {
		return fmt.Errorf("lost the Testkube observability suite")
	}
	return nil
}

// TestTenantPullSecretAdmissionRemainsInCI rejects mutations that omit, misroute or mask admission.
func TestTenantPullSecretAdmissionRemainsInCI(t *testing.T) {
	wf := canonicalCIWorkflow(t)
	if err := tenantPullSecretCIContract(wf); err != nil {
		t.Fatal(err)
	}
	for _, mutation := range []string{
		"missing", "skip", "tolerate", "comment", "mask", "unsafe-shell", "job-skip", "job-tolerate",
		"wrong-suite", "unconditional", "matrix-missing", "matrix-duplicate", "matrix-exclude", "matrix-unbounded", "matrix-cancel", "matrix-expression", "matrix-array", "matrix-null",
	} {
		t.Run(mutation, func(t *testing.T) {
			w := canonicalCIWorkflow(t)
			j := w.Jobs["validate-cluster-policies"]
			matrix, ok := j.Strategy.Matrix.(map[string]any)
			if !ok {
				t.Fatal("native policy matrix is not a literal mapping")
			}
			found := 0
			for i := range j.Steps {
				s := &j.Steps[i]
				if !strings.Contains(s.Run, observabilitySuiteCommand) {
					continue
				}
				found++
				switch mutation {
				case "missing":
					s.Run = ""
				case "skip":
					s.If = "false"
				case "tolerate":
					s.ContinueOnError = true
				case "comment":
					s.Run = "# " + observabilitySuiteCommand
				case "mask":
					s.Run += " || true"
				case "unsafe-shell":
					s.Shell = "bash {0}"
				case "job-skip":
					j.If = "false"
				case "job-tolerate":
					j.ContinueOnError = true
				case "wrong-suite":
					s.If = "matrix.suite == 'unknown'"
				case "unconditional":
					s.If = ""
				case "matrix-missing":
					delete(matrix, "suite")
				case "matrix-duplicate":
					matrix["suite"] = []any{"fixtures", "tenant", "services", "placement", "storage", "storage"}
				case "matrix-exclude":
					matrix["exclude"] = []any{map[string]any{"suite": "observability"}}
				case "matrix-unbounded":
					j.Strategy.MaxParallel = 6
				case "matrix-cancel":
					j.Strategy.FailFast = true
				case "matrix-expression":
					j.Strategy.Matrix = "${{ fromJSON(needs.prepare.outputs.matrix) }}"
				case "matrix-array":
					j.Strategy.Matrix = []any{"fixtures"}
				case "matrix-null":
					j.Strategy.Matrix = nil
				}
			}
			if found != 1 {
				t.Fatal("admission mutation did not select one actual Testkube step")
			}
			w.Jobs["validate-cluster-policies"] = j
			if tenantPullSecretCIContract(w) == nil {
				t.Fatal("admitted lost or neutralized admission controls")
			}
		})
	}
}

// pullSecretTestWorkflowContract requires an unconditional command in the
// fail-fast chain that produces the result checked by the GitHub runner.
func pullSecretTestWorkflowContract(body []byte) error {
	var testWorkflow struct {
		Metadata struct{ Name string } `yaml:"metadata"`
		Spec     struct {
			Steps []struct {
				Condition string
				Run       struct {
					Command []string
					Args    []string
				}
			}
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal(body, &testWorkflow); err != nil {
		return err
	}
	if testWorkflow.Metadata.Name != "platform-policy-observability" {
		return fmt.Errorf("lost the selected TestWorkflow")
	}

	count := 0
	for _, step := range testWorkflow.Spec.Steps {
		if step.Condition != "" || !slices.Equal(step.Run.Command, []string{"bash", "-e", "-u", "-o", "pipefail", "-c"}) ||
			len(step.Run.Args) != 1 {
			continue
		}
		lines := strings.Split(strings.TrimSpace(step.Run.Args[0]), "\n")
		if len(lines) < 4 || lines[0] != "{" ||
			strings.TrimSpace(lines[len(lines)-2]) != "echo 'PASS: all observability and controller policy assertions completed'" ||
			strings.TrimSpace(lines[len(lines)-1]) != "} 2>&1 | tee /data/artifacts/policy-observability.log" {
			continue
		}
		for _, line := range lines[1 : len(lines)-2] {
			command, chained := strings.CutSuffix(strings.TrimSpace(line), " &&")
			if !chained || !isSimpleCommandLine(command) {
				return fmt.Errorf("observability commands can hide a failure")
			}
			if command == pullSecretAdmissionCommand {
				count++
			}
		}
	}
	if count != 1 {
		return fmt.Errorf("lost pull-secret admission execution in Testkube")
	}
	return nil
}

func TestTenantPullSecretAdmissionRunsInTestkube(t *testing.T) {
	body, err := os.ReadFile("../../tests/testkube/workflows/policy-observability.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := pullSecretTestWorkflowContract(body); err != nil {
		t.Fatal(err)
	}

	for _, mutation := range []struct{ search, replacement string }{
		{pullSecretAdmissionCommand + " &&\n", ""},
		{pullSecretAdmissionCommand, "# " + pullSecretAdmissionCommand},
		{pullSecretAdmissionCommand, pullSecretAdmissionCommand + " || true"},
		{"pipefail, -c]", "-c]"},
		{"- name: Exercise observability and controller policy controls\n",
			"- name: Exercise observability and controller policy controls\n      condition: 'never'\n"},
	} {
		changed := strings.Replace(string(body), mutation.search, mutation.replacement, 1)
		if changed == string(body) {
			t.Fatalf("mutation did not change the TestWorkflow: %q", mutation.search)
		}
		if err := pullSecretTestWorkflowContract([]byte(changed)); err == nil {
			t.Fatalf("accepted disabled or masked admission: %q", mutation.replacement)
		}
	}
}

// TestPolicyMatrixRequiresSafeEffectiveShells checks failure propagation and shell-default precedence.
func TestPolicyMatrixRequiresSafeEffectiveShells(t *testing.T) {
	for _, scope := range []string{"step", "job", "workflow"} {
		t.Run(scope, func(t *testing.T) {
			wf := canonicalCIWorkflow(t)
			j := wf.Jobs["validate-cluster-policies"]
			switch scope {
			case "step":
				found := false
				for i := range j.Steps {
					if j.Steps[i].Run != "" && j.Steps[i].If == "matrix.suite == 'fixtures'" {
						j.Steps[i].Shell = "bash {0}"
						found = true
					}
				}
				if !found {
					t.Fatal("no real fixture-suite step selected")
				}
			case "job":
				j.Defaults.Run.Shell = "bash {0}"
			case "workflow":
				wf.Defaults.Run.Shell = "bash {0}"
			}
			wf.Jobs["validate-cluster-policies"] = j
			if tenantPullSecretCIContract(wf) == nil {
				t.Fatal("accepted a native suite that can hide an earlier failure")
			}
		})
	}

	// A narrower safe default or explicit step shell must override an unsafe
	// inherited default. Check the same precedence the real runner resolves.
	for _, scope := range []string{"job", "step"} {
		t.Run("safe-override-"+scope, func(t *testing.T) {
			wf := canonicalCIWorkflow(t)
			wf.Defaults.Run.Shell = "bash {0}"
			j := wf.Jobs["validate-cluster-policies"]
			if scope == "job" {
				j.Defaults.Run.Shell = "bash"
			} else {
				j.Defaults.Run.Shell = "bash {0}"
				for i := range j.Steps {
					if j.Steps[i].Run != "" {
						j.Steps[i].Shell = "bash"
					}
				}
			}
			wf.Jobs["validate-cluster-policies"] = j
			if err := tenantPullSecretCIContract(wf); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestWorkflowParserAcceptsUnrelatedExpressionMatrix keeps valid unrelated workflows parseable.
func TestWorkflowParserAcceptsUnrelatedExpressionMatrix(t *testing.T) {
	const source = `on: pull_request
jobs:
  unrelated:
    strategy:
      matrix: ${{ fromJSON(needs.prepare.outputs.matrix) }}
    runs-on: ubuntu-latest
    steps:
      - run: echo fixture
`
	var wf workflow
	if err := yaml.Unmarshal([]byte(source), &wf); err != nil {
		t.Fatalf("valid expression matrix disabled the shared workflow parser: %v", err)
	}
}

func tenantBindContract(graphBody, roleBody []byte) error {
	var graph struct {
		Spec struct {
			Resources []struct {
				Template struct {
					Kind    string
					RoleRef struct{ Kind, Name string } `yaml:"roleRef"`
				} `yaml:"template"`
			} `yaml:"resources"`
		} `yaml:"spec"`
	}
	var role tenantBindRole
	if err := yaml.Unmarshal(graphBody, &graph); err != nil {
		return err
	}
	if err := yaml.Unmarshal(roleBody, &role); err != nil {
		return err
	}
	want := []string{"tenant-edit", "tenant-external-dns", "tenant-external-dns-global", "tenant-webapp-edit"}
	referenced := map[string]bool{}
	for _, resource := range graph.Spec.Resources {
		template := resource.Template
		if template.Kind != "RoleBinding" && template.Kind != "ClusterRoleBinding" {
			continue
		}
		if template.RoleRef.Kind != "ClusterRole" || !slices.Contains(want, template.RoleRef.Name) {
			return fmt.Errorf("unreviewed Tenant role reference")
		}
		referenced[template.RoleRef.Name] = true
	}
	granted := map[string]bool{}
	for _, rule := range role.Rules {
		if !slices.Contains(rule.Verbs, "bind") && !slices.Contains(rule.Verbs, "*") {
			continue
		}
		if !slices.Equal(rule.Verbs, []string{"bind"}) || !slices.Equal(rule.APIGroups, []string{"rbac.authorization.k8s.io"}) || !slices.Equal(rule.Resources, []string{"clusterroles"}) || len(rule.ResourceNames) == 0 {
			return fmt.Errorf("unbounded Tenant bind grant")
		}
		for _, name := range rule.ResourceNames {
			if !slices.Contains(want, name) || granted[name] {
				return fmt.Errorf("extra Tenant bind grant: %s", name)
			}
			granted[name] = true
		}
	}
	for _, name := range want {
		if !referenced[name] || !granted[name] {
			return fmt.Errorf("Tenant constructor and scoped bind grant differ for %s", name)
		}
	}
	return nil
}

func TestTenantBindGrantMatchesActualConstructor(t *testing.T) {
	graph, err := os.ReadFile("../../k8s/bases/infrastructure/resource-graph-definitions/tenant/resource-graph-definition.yaml")
	if err != nil {
		t.Fatal(err)
	}
	role, err := os.ReadFile("../../k8s/bases/infrastructure/resource-graph-definitions/tenant/cluster-role.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := tenantBindContract(graph, role); err != nil {
		t.Fatal(err)
	}
	var parsed tenantBindRole
	if err := yaml.Unmarshal(role, &parsed); err != nil {
		t.Fatal(err)
	}
	for _, mutation := range []string{"missing", "wildcard", "edit", "admin", "wrong-group", "wrong-kind", "all-verbs"} {
		t.Run(mutation, func(t *testing.T) {
			var changed tenantBindRole
			if err := yaml.Unmarshal(role, &changed); err != nil {
				t.Fatal(err)
			}
			found := 0
			for i := range changed.Rules {
				r := &changed.Rules[i]
				if !slices.Contains(r.Verbs, "bind") {
					continue
				}
				found++
				switch mutation {
				case "missing":
					r.ResourceNames = slices.DeleteFunc(r.ResourceNames, func(v string) bool { return v == "tenant-edit" })
				case "wildcard":
					r.ResourceNames = []string{"*"}
				case "edit", "admin":
					r.ResourceNames = append(r.ResourceNames, mutation)
				case "wrong-group":
					r.APIGroups = []string{""}
				case "wrong-kind":
					r.Resources = []string{"roles"}
				case "all-verbs":
					r.Verbs = []string{"*"}
				}
			}
			if found != 1 {
				t.Fatal("no unique real bind rule mutated")
			}
			body, err := yaml.Marshal(changed)
			if err != nil {
				t.Fatal(err)
			}
			if err := tenantBindContract(graph, body); err == nil {
				t.Fatal("accepted missing or excessive Tenant binding authority")
			}
		})
	}
}

// canonicalCIWorkflow loads the actual workflow so every mutation starts from shipping source.
func canonicalCIWorkflow(t *testing.T) workflow {
	t.Helper()
	body, err := os.ReadFile("../../.github/workflows/ci.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var wf workflow
	if err := yaml.Unmarshal(body, &wf); err != nil {
		t.Fatal(err)
	}
	return wf
}

// Every non-comment line in this fixed CI block must remain a simple command.
// This reuses the existing positive shell grammar, so an earlier exit, disabled
// errexit or conditional cannot make a later textual mention count as coverage.
func canonicalCommandCount(script, command string) int {
	count := 0
	for _, raw := range strings.Split(script, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !isSimpleCommandLine(line) {
			return 0
		}
		if strings.Join(strings.Fields(line), " ") == command {
			count++
		}
	}
	return count
}
