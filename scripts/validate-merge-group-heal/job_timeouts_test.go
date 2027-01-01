package main

import (
	"slices"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestCIJobTimeouts(t *testing.T) {
	workflow := readRepository(t, ".github/workflows/ci.yaml")
	for _, violation := range ciJobTimeoutViolations(t, workflow) {
		t.Error(violation)
	}
}

func ciJobTimeoutViolations(t *testing.T, data string) []string {
	t.Helper()
	var workflow struct {
		Jobs map[string]map[string]yaml.Node `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(data), &workflow); err != nil {
		t.Fatalf("parse CI workflow: %v", err)
	}
	if len(workflow.Jobs) == 0 {
		t.Fatal("CI workflow has no jobs")
	}

	var violations []string
	for id, job := range workflow.Jobs {
		timeout, hasTimeout := job["timeout-minutes"]
		switch id {
		case "deploy-prod", "heal-prod-on-failure":
			if hasTimeout {
				violations = append(violations, id+": remove the job-level timeout-minutes")
			}
		default:
			if _, runsOn := job["runs-on"]; !runsOn {
				continue
			}
			var minutes int
			if timeout.Kind != yaml.ScalarNode || timeout.ShortTag() != "!!int" ||
				timeout.Decode(&minutes) != nil || minutes < 1 || minutes > 360 {
				violations = append(violations, id+": set job-level timeout-minutes to a literal integer from 1 to 360")
			}
		}
	}
	slices.Sort(violations)
	return violations
}

func TestCIJobTimeoutsFixtures(t *testing.T) {
	const runner = "    runs-on: ubuntu-latest\n"
	const timeout = "    timeout-minutes: "
	for _, tc := range []struct {
		name, job, fields string
		wantViolation     bool
	}{
		{"lower bound", "validate", runner + timeout + "1\n", false},
		{"upper bound", "validate", runner + timeout + "360\n", false},
		{"zero", "validate", runner + timeout + "0\n", true},
		{"above upper bound", "validate", runner + timeout + "361\n", true},
		{"quoted number", "validate", runner + timeout + `"10"` + "\n", true},
		{"float", "validate", runner + timeout + "10.0\n", true},
		{"expression", "validate", runner + timeout + "${{ matrix.timeout }}\n", true},
		{"step timeout only", "validate", runner + "    steps:\n      - timeout-minutes: 10\n", true},
		{"reusable workflow", "call", "    uses: ./.github/workflows/reusable.yaml\n", false},
		{"production deploy", "deploy-prod", runner, false},
		{"production heal", "heal-prod-on-failure", runner, false},
		{"production deploy with null timeout", "deploy-prod", runner + timeout + "null\n", true},
		{"production heal with timeout", "heal-prod-on-failure", runner + timeout + "10\n", true},
		{"similar job name", "deploy-prod-test", runner, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			violations := ciJobTimeoutViolations(t, "jobs:\n  "+tc.job+":\n"+tc.fields)
			if got := len(violations) > 0; got != tc.wantViolation {
				t.Errorf("job %q: violations = %q, want violation = %t", tc.job, violations, tc.wantViolation)
			}
		})
	}
}
