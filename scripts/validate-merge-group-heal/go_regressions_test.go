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
		Uses        string            `yaml:"uses"`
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
	if job.Uses != "./.github/workflows/testkube.yaml" || len(job.Steps) != 0 {
		t.Fatal("full Go regressions must use the single repository Testkube workflow")
	}
	testkube := readNamedRegressionWorkflow(t, "testkube.yaml")
	if _, ok := testkube.On["workflow_call"]; !ok {
		t.Fatal("Testkube must accept calls from required CI")
	}
	if _, duplicate := testkube.On["pull_request"]; duplicate {
		t.Fatal("required Go regressions must run once on pull requests")
	}
	runner, exists := testkube.Jobs["smtp"]
	if !exists || runner.If != "" || runner.Continue != nil || len(runner.Strategy.Matrix) != 0 {
		t.Fatal("the Testkube Go runner must run unconditionally as one job")
	}
	var smtp, complete int
	for _, step := range runner.Steps {
		if step.If != "" || step.Continue != nil {
			continue
		}
		if strings.Contains(step.Run, "testkube run testworkflow platform-smtp-regressions --watch") &&
			strings.Contains(step.Run, `--config "expectedRevision=$GITHUB_SHA"`) {
			smtp++
		}
		if strings.Contains(step.Run, "for suite in platform-go-module-guards platform-go-regressions;") &&
			strings.Contains(step.Run, `testkube run testworkflow "$suite" --watch`) &&
			strings.Contains(step.Run, `--config "expectedRevision=$GITHUB_SHA"`) {
			complete++
		}
	}
	if smtp != 1 || complete != 1 {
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
