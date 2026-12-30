package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const (
	rootGoSuite      = "go test -parallel 8 -timeout 20m ./..."
	laneStateGoSuite = "go -C scripts/kagent-harness/cmd/lane-state test -mod=readonly -parallel 8 -timeout 20m ."
)

type regressionRunDefaults struct {
	Run struct {
		WorkingDirectory string `yaml:"working-directory"`
	} `yaml:"run"`
}

type regressionWorkflow struct {
	Defaults regressionRunDefaults `yaml:"defaults"`
	Jobs     map[string]struct {
		Defaults    regressionRunDefaults `yaml:"defaults"`
		If          string                `yaml:"if"`
		Needs       []string              `yaml:"needs"`
		Continue    any                   `yaml:"continue-on-error"`
		Permissions map[string]string     `yaml:"permissions"`
		Strategy    struct {
			FailFast    *bool               `yaml:"fail-fast"`
			MaxParallel int                 `yaml:"max-parallel"`
			Matrix      map[string][]string `yaml:"matrix"`
		} `yaml:"strategy"`
		Steps []struct {
			Name             string            `yaml:"name"`
			If               string            `yaml:"if"`
			Run              string            `yaml:"run"`
			Continue         any               `yaml:"continue-on-error"`
			Env              map[string]string `yaml:"env"`
			WorkingDirectory string            `yaml:"working-directory"`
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
	data, err := os.ReadFile("../../.github/workflows/ci.yaml")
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
	// Keep the bounded test concurrency and explicit per-package timeout in
	// the pinned command without allowing package filters or skipped results.
	positions := make(map[string]int)
	for command, condition := range map[string]string{
		"shellcheck scripts/check-go-modules-tidy.sh scripts/tests/test-go-modules-tidy.sh": "",
		"bash scripts/tests/test-go-modules-tidy.sh":                                        "",
		"bash scripts/check-go-modules-tidy.sh":                                             "",
		rootGoSuite:                                                                         "",
		laneStateGoSuite:                                                                    "",
	} {
		found := false
		for name, candidate := range workflow.Jobs {
			for index, step := range candidate.Steps {
				if strings.TrimSpace(step.Run) != command {
					continue
				}
				if name != "validate-go-regressions" || step.If != condition || step.Continue != nil {
					t.Fatalf("regression command %q must run with condition %q and propagate failures", command, condition)
				}
				for _, directory := range []string{
					workflow.Defaults.Run.WorkingDirectory,
					candidate.Defaults.Run.WorkingDirectory,
					step.WorkingDirectory,
				} {
					if directory != "" && directory != "." && directory != "./" {
						t.Fatalf("complete suite must run from repository root, not %q: %s", directory, command)
					}
				}
				if found {
					t.Fatalf("duplicate complete-suite invocation: %s", command)
				}
				found = true
				positions[command] = index
			}
		}
		if !found {
			t.Fatalf("complete suite was removed or narrowed: %s", command)
		}
	}
	if positions["bash scripts/tests/test-go-modules-tidy.sh"] >= positions["bash scripts/check-go-modules-tidy.sh"] ||
		positions["bash scripts/check-go-modules-tidy.sh"] >= positions[rootGoSuite] ||
		positions["bash scripts/check-go-modules-tidy.sh"] >= positions[laneStateGoSuite] {
		t.Fatal("module refusal controls and all-module guard must pass before the full Go suite")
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

// The job starts from packages that main compiled. Go may report a stored result
// instead of running a test, so the suite must refuse stored results itself.
func TestFullGoSuiteRefusesStoredResults(t *testing.T) {
	type environment struct {
		Env  map[string]string `yaml:"env"`
		Jobs map[string]struct {
			Env   map[string]string `yaml:"env"`
			Steps []struct {
				Run  string            `yaml:"run"`
				Uses string            `yaml:"uses"`
				Env  map[string]string `yaml:"env"`
				With map[string]string `yaml:"with"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	savers := make(map[string]int)
	found := make(map[string]bool)
	files, err := filepath.Glob("../../.github/workflows/*.y*ml")
	if err != nil || len(files) == 0 {
		t.Fatalf("no workflows found: %v", err)
	}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if filepath.Base(file) != "ci.yaml" && !strings.Contains(string(data), "go-tests-v1") {
			continue
		}
		var workflow environment
		if err := yaml.Unmarshal(data, &workflow); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		for name, job := range workflow.Jobs {
			for _, step := range job.Steps {
				if strings.HasPrefix(step.With["key"], "go-tests-v1") && !strings.HasPrefix(step.Uses, "actions/cache/restore@") {
					savers[filepath.Base(file)+" "+name]++
				}
				command := strings.TrimSpace(step.Run)
				if command != rootGoSuite && command != laneStateGoSuite {
					continue
				}
				found[command] = true
				if step.Env["GOFLAGS"] != "-count=1" || len(step.Env) != 1 {
					t.Errorf("the complete suite must run with GOFLAGS=-count=1 alone, not %v", step.Env)
				}
				if job.Env["GOFLAGS"] != "" || workflow.Env["GOFLAGS"] != "" {
					t.Error("no other GOFLAGS may apply to the complete suite")
				}
			}
		}
	}
	for _, command := range []string{rootGoSuite, laneStateGoSuite} {
		if !found[command] {
			t.Errorf("the complete suite was not found: %s", command)
		}
	}
	if len(savers) != 1 || savers["validate-main.yaml share-compiled-go-tests"] != 1 {
		t.Errorf("only main's compile job may save the shared packages, not %v", savers)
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
