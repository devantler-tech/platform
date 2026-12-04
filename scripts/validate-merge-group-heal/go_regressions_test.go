package main

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type regressionWorkflow struct {
	On   map[string]any `yaml:"on"`
	Jobs map[string]struct {
		If          string            `yaml:"if"`
		Needs       []string          `yaml:"needs"`
		Env         map[string]string `yaml:"env"`
		Continue    any               `yaml:"continue-on-error"`
		Permissions map[string]string `yaml:"permissions"`
		Strategy    struct {
			FailFast    *bool               `yaml:"fail-fast"`
			MaxParallel int                 `yaml:"max-parallel"`
			Matrix      map[string][]string `yaml:"matrix"`
		} `yaml:"strategy"`
		Steps []struct {
			Name     string            `yaml:"name"`
			If       string            `yaml:"if"`
			Run      string            `yaml:"run"`
			Continue any               `yaml:"continue-on-error"`
			Env      map[string]string `yaml:"env"`
		} `yaml:"steps"`
	} `yaml:"jobs"`
}

func unpartitionedGoSuite(workflow regressionWorkflow) bool {
	strategy := workflow.Jobs["validate-go-regressions"].Strategy
	return strategy.FailFast == nil && strategy.MaxParallel == 0 && len(strategy.Matrix) == 0
}

// The complete suite is one job: a matrix would only reintroduce package
// partitions that one leg could silently narrow (the bridge partition retired
// with platform#6272).
func TestFullGoSuiteIsUnpartitioned(t *testing.T) {
	if !unpartitionedGoSuite(readRegressionWorkflow(t)) {
		t.Fatal("the complete Go suite must run as one unpartitioned job")
	}
	workflow := readRegressionWorkflow(t)
	job := workflow.Jobs["validate-go-regressions"]
	job.Strategy.Matrix = map[string][]string{"suite": {"helpers"}}
	workflow.Jobs["validate-go-regressions"] = job
	if unpartitionedGoSuite(workflow) {
		t.Fatal("accepted a partitioned matrix")
	}
}

// readRegressionWorkflow loads the actual CI workflow rather than a separate fixture.
func readRegressionWorkflow(t *testing.T) regressionWorkflow {
	t.Helper()
	return readNamedRegressionWorkflow(t, "ci.yaml")
}

func readNamedRegressionWorkflow(t *testing.T, name string) regressionWorkflow {
	t.Helper()
	data, err := os.ReadFile("../../.github/workflows/" + name)
	if err != nil {
		t.Fatal(err)
	}
	var workflow regressionWorkflow
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	return workflow
}

// Full-suite work is independent of path classification. Serializing it ahead
// of changes delays every selected validator without adding a safety barrier.
func TestFullGoRegressionsRunIndependently(t *testing.T) {
	workflow := readRegressionWorkflow(t)
	job, found := workflow.Jobs["validate-go-regressions"]
	if !found {
		t.Fatal("full Go regressions need an independent validation job")
	}
	if len(job.Needs) != 0 || job.If != "" || job.Continue != nil {
		t.Fatal("full regressions must start independently and run unconditionally")
	}
	if len(job.Permissions) != 1 || job.Permissions["contents"] != "read" {
		t.Fatal("the regression runner needs only read-only checkout permission")
	}
	if !unpartitionedGoSuite(workflow) {
		t.Fatal("complete Go coverage requires one unpartitioned job")
	}
	manual := readNamedRegressionWorkflow(t, "testkube.yaml")
	if _, duplicate := manual.On["pull_request"]; duplicate {
		t.Fatal("required Go regressions must run once on pull requests")
	}
	for _, entry := range []struct {
		name     string
		key      string
		selected string
		spec     regressionWorkflow
	}{
		{"required CI", "validate-go-regressions", "go", workflow},
		{"manual dispatch", "smtp", "${{ inputs.suite }}", manual},
	} {
		job := entry.spec.Jobs[entry.key]
		if job.Env["TESTKUBE_SUITE"] != entry.selected {
			t.Fatalf("%s must select the required Go and SMTP suites", entry.name)
		}
		var runs int
		for _, step := range job.Steps {
			if step.If == "env.TESTKUBE_SUITE == 'go'" && step.Continue == nil && step.Run == "bash tests/testkube/run-go-suites.sh" {
				runs++
			}
		}
		if runs != 1 {
			t.Fatalf("%s must run the shared Testkube suite script once", entry.name)
		}
	}
	suiteScript, err := os.ReadFile("../../tests/testkube/run-go-suites.sh")
	if err != nil {
		t.Fatal(err)
	}
	script := string(suiteScript)
	if !strings.HasPrefix(script, "#!/usr/bin/env bash\nset -euo pipefail\n") ||
		strings.Count(script, "testkube run testworkflow platform-smtp-regressions --watch") != 2 ||
		strings.Count(script, "for suite in platform-go-module-guards platform-go-regressions;") != 1 ||
		strings.Count(script, `testkube run testworkflow "$suite" --watch`) != 1 ||
		strings.Count(script, `--config "expectedRevision=$GITHUB_SHA"`) != 2 {
		t.Fatal("the Testkube runner must wait on each revision-bound regression suite once")
	}
	for _, name := range []string{"deploy-prod", "ci-required-checks"} {
		if !slices.Contains(workflow.Jobs[name].Needs, "validate-go-regressions") {
			t.Fatalf("%s must wait for full Go regressions", name)
		}
	}
	deploy := workflow.Jobs["deploy-prod"]
	if deploy.Continue != nil || strings.Contains(deploy.If, "always(") || strings.Contains(deploy.If, "cancelled(") || strings.Contains(deploy.If, "failure(") {
		t.Fatal("deployment must not bypass failed or skipped dependencies")
	}
}

// Execute the actual aggregate guard: GitHub considers some skipped checks
// successful, but an unconditional full suite has no legitimate skipped result.
func TestFullGoRegressionsRejectEveryNonSuccessResult(t *testing.T) {
	workflow := readRegressionWorkflow(t)
	gate := workflow.Jobs["ci-required-checks"]
	if gate.If != "always()" {
		t.Fatal("the aggregate must still run after a failed dependency")
	}
	for _, step := range gate.Steps {
		if step.Name != "🧪 Require complete Go regressions" {
			continue
		}
		if step.If != "" || step.Continue != nil || step.Env["REGRESSION_RESULT"] != "${{ needs.validate-go-regressions.result }}" {
			t.Fatal("full-suite result enforcement must be unconditional and bind the real job")
		}
		for _, result := range []string{"success", "failure", "cancelled", "skipped", "", "unknown"} {
			t.Run(result, func(t *testing.T) {
				command := exec.Command("bash", "-e", "-o", "pipefail", "-c", step.Run)
				command.Env = append(os.Environ(), "REGRESSION_RESULT="+result)
				output, err := command.CombinedOutput()
				if (err == nil) != (result == "success") {
					t.Fatalf("result %q: error=%v, output=%s", result, err, output)
				}
			})
		}
		return
	}
	t.Fatal("required aggregate has no full-suite result enforcement")
}
