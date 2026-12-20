package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestCancelledDeployReceipt(t *testing.T) {
	t.Parallel()

	data, err := os.ReadFile("../../.github/workflows/ci.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				Run string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	steps := workflow.Jobs["classify-cancelled-deploy"].Steps
	if len(steps) != 1 || steps[0].Run == "" {
		t.Fatal("expected one inline classification step")
	}

	const sha = "0123456789abcdef0123456789abcdef01234567"
	const completed = "2026-12-20T21:52:26Z"
	// Use the step as written in CI, with only the GitHub API calls substituted.
	gh := `#!/usr/bin/env bash
set -euo pipefail
case "$*" in
  'api --paginate --slurp repos/devantler-tech/platform/actions/runs/50/attempts/1/jobs?per_page=100')
    cat "$FIXTURE_DIR/list"
    ;;
  'api repos/devantler-tech/platform/actions/jobs/70')
    cat "$FIXTURE_DIR/job"
    ;;
  *) exit 99 ;;
esac
`
	write := func(t *testing.T, path string, value []byte, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, value, mode); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		name         string
		fields       map[string]any
		confirmation map[string]any
		missingField string
		attempt      string
		missingList  bool
		missingJob   bool
		duplicate    bool
		wantSkip     bool
	}{
		{name: "never assigned", wantSkip: true},
		{name: "never evaluated the deployment job name", fields: map[string]any{
			"name": "needs.changes.outputs.production == 'false' && '🚀 Nothing to deploy to Prod' || '🚀 Deploy to Prod'",
		}, wantSkip: true},
		{name: "lookalike job name", fields: map[string]any{"name": "another 🚀 Deploy to Prod"}},
		{name: "explicit null runner metadata", fields: map[string]any{
			"runner_id": nil, "runner_name": nil, "runner_group_id": nil, "runner_group_name": nil,
		}, wantSkip: true},
		{name: "runner assigned without reported steps", fields: map[string]any{"runner_id": 41}},
		{name: "runner name present without ID", fields: map[string]any{"runner_name": "GitHub Actions"}},
		{name: "running production step was cancelled", fields: map[string]any{
			"steps": []map[string]string{{"name": "Deploy to Production", "conclusion": "cancelled"}},
		}},
		{name: "missing runner ID", missingField: "runner_id"},
		{name: "missing steps", missingField: "steps"},
		{name: "still in progress", fields: map[string]any{"status": "in_progress"}},
		{name: "failed deploy", fields: map[string]any{"conclusion": "failure"}},
		{name: "successful deploy", fields: map[string]any{"conclusion": "success"}},
		{name: "different SHA", fields: map[string]any{"head_sha": strings.Repeat("0", 40)}},
		{name: "different run", fields: map[string]any{"run_id": 51}},
		{name: "different attempt", fields: map[string]any{"run_attempt": 2}},
		{name: "rerun may have changed production earlier", attempt: "2"},
		{name: "duplicate deploy records on different pages", duplicate: true},
		{name: "listing unavailable", missingList: true},
		{name: "job endpoint unavailable", missingJob: true},
		{name: "job endpoint reports a runner", confirmation: map[string]any{"runner_id": 41}},
		{name: "job endpoint identifies another job", confirmation: map[string]any{"id": 71}},
		{name: "job endpoint reports a different completion time", confirmation: map[string]any{
			"completed_at": "2026-12-20T21:52:27Z",
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			write(t, filepath.Join(dir, "gh"), []byte(gh), 0o700)
			job := map[string]any{
				"id": 70, "run_id": 50, "run_attempt": 1, "head_sha": sha,
				"name": "🚀 Deploy to Prod", "status": "completed", "conclusion": "cancelled",
				"completed_at": completed, "runner_id": 0, "runner_name": "",
				"runner_group_id": 0, "runner_group_name": "", "steps": []any{},
			}
			for key, value := range tt.fields {
				job[key] = value
			}
			delete(job, tt.missingField)
			marshal := func(value any) []byte {
				t.Helper()
				data, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				return data
			}
			page := map[string]any{"total_count": 1, "jobs": []any{job}}
			pages := []any{page}
			if tt.duplicate {
				page["total_count"] = 2
				pages = append(pages, page)
			}
			if !tt.missingList {
				write(t, filepath.Join(dir, "list"), marshal(pages), 0o600)
			}
			for key, value := range tt.confirmation {
				job[key] = value
			}
			if !tt.missingJob {
				write(t, filepath.Join(dir, "job"), marshal(job), 0o600)
			}
			attempt := tt.attempt
			if attempt == "" {
				attempt = "1"
			}
			output := filepath.Join(dir, "output")
			write(t, output, nil, 0o600)
			cmd := exec.Command("bash", "-e", "-o", "pipefail", "-c", steps[0].Run)
			cmd.Env = append(os.Environ(),
				"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "FIXTURE_DIR="+dir,
				"GITHUB_REPOSITORY=devantler-tech/platform", "GITHUB_RUN_ID=50",
				"GITHUB_RUN_ATTEMPT="+attempt, "GITHUB_SHA="+sha, "GITHUB_OUTPUT="+output,
			)
			if log, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("classify cancelled deploy: %v\n%s", err, log)
			}
			got, err := os.ReadFile(output)
			if err != nil {
				t.Fatal(err)
			}
			want := ""
			if tt.wantSkip {
				want = "never_started=true\n"
			}
			if string(got) != want {
				t.Fatalf("classifier output = %q, want %q", got, want)
			}
		})
	}
}
