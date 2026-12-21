package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestCancellationReceiptKeepsRecoveryEligibleOnUncertainty(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, from, to string
	}{
		{"takes the production lock", "    timeout-minutes: 2", "    timeout-minutes: 2\n    concurrency: prod-deploy"},
		{"uses the production environment", "    timeout-minutes: 2", "    timeout-minutes: 2\n    environment: prod"},
		{"widens token access", "      actions: read", "      actions: write"},
		{"lets a failed proof pass", "        shell: bash\n        env:\n          GH_TOKEN", "        shell: bash\n        continue-on-error: true\n        env:\n          GH_TOKEN"},
		{"reuses an earlier attempt", "github.run_attempt == 1 && needs.changes", "github.run_attempt >= 1 && needs.changes"},
		{"accepts a failed receipt", "needs.classify-cancelled-deploy.result != 'success'", "needs.classify-cancelled-deploy.result != 'failure'"},
		{"accepts a missing receipt", "needs.classify-cancelled-deploy.outputs.never_started != 'true'", "needs.classify-cancelled-deploy.outputs.never_started == 'true'"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			workflow := strings.Replace(validWorkflow, tt.from, tt.to, 1)
			if workflow == validWorkflow {
				t.Fatal("fixture mutation did not change the workflow")
			}
			if err := validateWorkflowContract(workflow); err == nil {
				t.Fatal("invalid cancellation receipt contract was accepted")
			}
		})
	}
}

func TestActualCancellationReceipt(t *testing.T) {
	t.Parallel()
	workflow, err := os.ReadFile("../../.github/workflows/ci.yaml")
	if err != nil {
		t.Fatal(err)
	}
	job, ok := extractJob(string(workflow), cancellationJobKey)
	if !ok {
		t.Fatal("missing cancellation receipt job")
	}
	var actual cancellationReceiptJob
	if err := yaml.Unmarshal([]byte(job), &actual); err != nil {
		t.Fatal(err)
	}
	if len(actual.Steps) != 1 {
		t.Fatalf("want one receipt step, got %d", len(actual.Steps))
	}
	// Field values from the never-assigned production job in run 50639631182.
	const cancelled = `{"name":"🚀 Deploy to Prod","id":156324904072,
	  "head_sha":"a001d20c5c7c64e89492551c09da51932d291050","run_id":50639631182,
	  "run_attempt":1,"status":"completed","conclusion":"cancelled","steps":[],
	  "runner_id":0,"runner_name":"","runner_group_id":0,"runner_group_name":""}`
	const other = `{"name":"CI - Required Checks","id":156324904073}`
	const unresolvedName = "needs.changes.outputs.production == 'false' && '🚀 Nothing to deploy to Prod' || '🚀 Deploy to Prod'"
	unresolvedJob := strings.Replace(cancelled, "🚀 Deploy to Prod", unresolvedName, 1)
	unresolvedJob = strings.Replace(unresolvedJob,
		`"runner_id":0,"runner_name":"","runner_group_id":0,"runner_group_name":""`,
		`"runner_id":null,"runner_name":null,"runner_group_id":null,"runner_group_name":null`, 1)
	page := func(count int, jobs ...string) string {
		return fmt.Sprintf(`{"total_count":%d,"jobs":[%s]}`, count, strings.Join(jobs, ","))
	}
	change := func(from, to string) string {
		if !strings.Contains(cancelled, from) {
			t.Fatalf("fixture field %q is missing", from)
		}
		return page(1, strings.Replace(cancelled, from, to, 1))
	}
	dir := t.TempDir()
	const fakeGH = `#!/bin/bash
set -eu
[[ "$#" == 2 && "$1" == api &&
   "$2" == 'repos/devantler-tech/platform/actions/runs/50639631182/attempts/1/jobs?per_page=100' ]]
printf '%s\n' "$GH_FIXTURE_PAYLOAD"
[[ "$GH_FIXTURE_FAIL" == false ]]
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(fakeGH), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, payload string
		apiFailure    bool
		parseFailure  bool
		proven        bool
	}{
		{name: "never assigned", payload: page(2, cancelled, other), proven: true},
		{name: "runner explicitly null", payload: change(`"runner_id":0`, `"runner_id":null`), proven: true},
		{name: "unresolved display name", payload: page(1, unresolvedJob), proven: true},
		{name: "runner assigned without steps", payload: change(`"runner_id":0`, `"runner_id":7`)},
		{name: "runner field omitted", payload: change(`"runner_id":0,`, "")},
		{name: "named runner conflicts with absent ID", payload: change(`"runner_name":""`, `"runner_name":"GitHub Actions 7"`)},
		{name: "runner name omitted", payload: change(`"runner_name":"",`, "")},
		{name: "runner group ID conflicts with absent runner", payload: change(`"runner_group_id":0`, `"runner_group_id":7`)},
		{name: "runner group name conflicts with absent runner", payload: change(`"runner_group_name":""`, `"runner_group_name":"GitHub Actions"`)},
		{name: "runner group ID omitted", payload: change(`"runner_group_id":0,`, "")},
		{name: "runner group name omitted", payload: change(`,"runner_group_name":""`, "")},
		{name: "step ran without a reported runner", payload: change(`"steps":[]`, `"steps":[{"name":"Set up job"}]`)},
		{name: "step list null", payload: change(`"steps":[]`, `"steps":null`)},
		{name: "step list omitted", payload: change(`,"steps":[]`, "")},
		{name: "other conclusion", payload: change(`"cancelled"`, `"failure"`)},
		{name: "not yet terminal", payload: change(`"completed"`, `"in_progress"`)},
		{name: "wrong attempt", payload: change(`"run_attempt":1`, `"run_attempt":2`)},
		{name: "wrong run", payload: change(`"run_id":50639631182`, `"run_id":1`)},
		{name: "wrong revision", payload: change(`a001d20c5c7c64e89492551c09da51932d291050`, "other")},
		{name: "partial page", payload: page(101, cancelled)},
		{name: "multiple response documents", payload: page(1, cancelled) + "\n" + page(1, other)},
		{name: "ambiguous deploy", payload: page(2, cancelled, unresolvedJob)},
		{name: "similar display name", payload: change("🚀 Deploy to Prod", "🚀 Deploy to Prod preview")},
		{name: "no deploy", payload: page(1, other)},
		{name: "malformed JSON", payload: "not JSON", parseFailure: true},
		{name: "API fails with partial output", payload: page(1, cancelled), apiFailure: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			output := filepath.Join(t.TempDir(), "output")
			cmd := exec.Command("bash", "-e", "-o", "pipefail", "-c", actual.Steps[0].Run)
			cmd.Env = append(os.Environ(),
				"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
				"GITHUB_OUTPUT="+output,
				"GITHUB_REPOSITORY=devantler-tech/platform",
				"GITHUB_RUN_ID=50639631182",
				"GITHUB_RUN_ATTEMPT=1",
				"GITHUB_SHA=a001d20c5c7c64e89492551c09da51932d291050",
				"GH_FIXTURE_PAYLOAD="+tt.payload,
				fmt.Sprintf("GH_FIXTURE_FAIL=%t", tt.apiFailure),
			)
			log, err := cmd.CombinedOutput()
			if (err != nil) != (tt.apiFailure || tt.parseFailure) {
				t.Fatalf("receipt step error = %v, output = %s", err, log)
			}
			receipt, err := os.ReadFile(output)
			if tt.proven {
				if err != nil || string(receipt) != "never_started=true\n" {
					t.Fatalf("receipt = %q, error = %v", receipt, err)
				}
			} else if !os.IsNotExist(err) {
				t.Fatalf("unexpected receipt %q, error = %v", receipt, err)
			}
		})
	}
}
