package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestProviderWorkflowUsesSignedMainAfterQueueing(t *testing.T) {
	const workflow = ".github/workflows/verify-portal-google-calendar.yaml"
	const original = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const current = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	content, err := os.ReadFile(filepath.Join("..", "..", workflow))
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		Jobs map[string]struct {
			Environment string
			Concurrency struct {
				Group string
				Queue string
			}
			Steps []struct {
				ID   string
				Run  string
				With map[string]string
				Env  map[string]string
			}
		}
	}
	if err := yaml.Unmarshal(content, &document); err != nil {
		t.Fatal(err)
	}
	job := document.Jobs["verify"]
	if job.Environment != "prod" || job.Concurrency.Group != "prod-deploy" || job.Concurrency.Queue != "max" {
		t.Fatal("the portal verifier must keep its protected production queue")
	}
	dispatch, source, recheck, checkout, credential := -1, -1, -1, -1, -1
	for index, step := range job.Steps {
		switch {
		case step.ID == "dispatch":
			dispatch = index
		case step.ID == "source":
			source = index
		case step.ID == "freshness":
			recheck = index
		case step.With["ref"] != "":
			checkout = index
		case step.Env["KUBE_CONFIG"] != "":
			credential = index
		}
	}
	const selected = "${{ steps.source.outputs.sha }}"
	if dispatch < 0 || source <= dispatch || checkout <= source || recheck <= checkout || credential != recheck+1 ||
		job.Steps[checkout].With["ref"] != selected || job.Steps[recheck].Env["SELECTED_SHA"] != selected {
		t.Fatal("the job must select signed main under the lock and recheck it immediately before using credentials")
	}

	assertCompanyStripeDispatch(t, job.Steps[dispatch].Run)
	assertStalwartRuntimeDispatch(t, job.Steps[dispatch].Run)
	if out, err := runCalendarWorkflowSource(t, job.Steps[source].Run, workflow, original, original, ""); err != nil || out != "sha="+original+"\n" {
		t.Fatalf("the workflow can no longer select main when it has not moved: %q, %v", out, err)
	}

	for _, test := range []struct {
		name, scenario string
		allowed        bool
	}{
		{name: "signed main advanced with identical workflow", allowed: true},
		{name: "workflow changed", scenario: "workflow"},
		{name: "unsigned main", scenario: "unsigned-main"},
		{name: "unsigned workflow source", scenario: "unsigned-workflow"},
		{name: "main no longer descends from the dispatch", scenario: "diverged"},
		{name: "unavailable commit API", scenario: "unavailable"},
	} {
		t.Run(test.name, func(t *testing.T) {
			out, err := runCalendarWorkflowSource(t, job.Steps[source].Run, workflow, original, current, test.scenario)
			if test.allowed {
				if err != nil || out != "sha="+current+"\n" {
					t.Fatalf("source selection did not bind the exact current commit: %q, %v", out, err)
				}
				return
			}
			if err == nil || out != "" {
				t.Fatalf("source selection accepted refused input: %q, %v", out, err)
			}
		})
	}
	if _, err := runCalendarWorkflowSource(t, job.Steps[recheck].Run, workflow, original, current, ""); err != nil {
		t.Fatalf("the verified selection was rejected before credential use: %v", err)
	}
	if _, err := runCalendarWorkflowSource(t, job.Steps[recheck].Run, workflow, original, current, "advanced-again"); err == nil {
		t.Fatal("the verifier could use credentials after main moved again")
	}
}

func assertStalwartRuntimeDispatch(t *testing.T, run string) {
	t.Helper()
	for _, digest := range []string{"", "latest", fixtureDigest()} {
		output := filepath.Join(t.TempDir(), "output")
		if err := os.WriteFile(output, nil, 0600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), "bash", "-c", run)
		cmd.Env = append(os.Environ(),
			"GITHUB_EVENT_NAME=workflow_dispatch", "RUNNER_ENVIRONMENT=github-hosted",
			"GITHUB_ACTOR=devantler", "CONFIRM=verify-portal-stalwart-calendar",
			"STALWART_IMAGE_DIGEST="+digest, "GITHUB_OUTPUT="+output)
		dispatchErr := cmd.Run()
		result, readErr := os.ReadFile(output)
		var want string
		if digest == fixtureDigest() {
			want = "provider=stalwart\nruntime_digest=" + digest + "\n"
		}
		if readErr != nil || string(result) != want || (dispatchErr == nil) != (want != "") {
			t.Fatal("protected Stalwart dispatch did not require a valid approved digest")
		}
	}
}

func assertCompanyStripeDispatch(t *testing.T, run string) {
	t.Helper()
	for _, trial := range []struct {
		name, actor, confirmation, want string
	}{
		{"authorized company check", "devantler", "verify-company-stripe-test", "provider=company-stripe-test\n"},
		{"authorized Pace check", "devantler", "verify-company-stripe-pace", "provider=company-stripe-pace\n"},
		{"authorized payment page check", "devantler", "verify-company-stripe-checkout", "provider=company-stripe-checkout\n"},
		{"wrong actor", "other", "verify-company-stripe-test", ""},
		{"unknown selection", "devantler", "verify-live-stripe", ""},
	} {
		t.Run(trial.name, func(t *testing.T) {
			output := filepath.Join(t.TempDir(), "output")
			if err := os.WriteFile(output, nil, 0600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), "bash", "-c", run)
			cmd.Env = append(os.Environ(),
				"GITHUB_EVENT_NAME=workflow_dispatch", "RUNNER_ENVIRONMENT=github-hosted",
				"GITHUB_ACTOR="+trial.actor, "CONFIRM="+trial.confirmation, "GITHUB_OUTPUT="+output)
			err := cmd.Run()
			actual, readErr := os.ReadFile(output)
			if readErr != nil || string(actual) != trial.want || (err == nil) != (trial.want != "") {
				t.Fatal("protected dispatch selected an unexpected provider")
			}
		})
	}
}

func runCalendarWorkflowSource(t *testing.T, run, workflow, original, current, scenario string) (string, error) {
	t.Helper()
	dir := t.TempDir()
	const github = `#!/bin/bash
set -euo pipefail
[[ "$1" == api ]]
workflow=".github/workflows/verify-portal-google-calendar.yaml"
case "$2" in
  */commits/main)
    if [[ "$SCENARIO" == unavailable ]]; then exit 23; fi
    verified=true
    sha=$SELECTED_SHA
    if [[ "$SCENARIO" == unsigned-main ]]; then verified=false; fi
    if [[ "$SCENARIO" == advanced-again ]]; then sha=cccccccccccccccccccccccccccccccccccccccc; fi
    printf '{"sha":"%s","commit":{"verification":{"verified":%s}}}\n' "$sha" "$verified"
    ;;
  */commits/"$GITHUB_WORKFLOW_SHA")
    verified=true
    if [[ "$SCENARIO" == unsigned-workflow ]]; then verified=false; fi
    printf '{"sha":"%s","commit":{"verification":{"verified":%s}}}\n' "$GITHUB_WORKFLOW_SHA" "$verified"
    ;;
  */compare/"$GITHUB_WORKFLOW_SHA...$SELECTED_SHA")
    status=ahead
    if [[ "$SCENARIO" == diverged ]]; then status=diverged; fi
    printf '{"status":"%s"}\n' "$status"
    ;;
  */contents/"$workflow?ref=$GITHUB_WORKFLOW_SHA")
    printf '{"type":"file","path":"%s","sha":"dddddddddddddddddddddddddddddddddddddddd"}\n' "$workflow"
    ;;
  */contents/"$workflow?ref=$SELECTED_SHA")
    blob=dddddddddddddddddddddddddddddddddddddddd
    if [[ "$SCENARIO" == workflow ]]; then blob=eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee; fi
    printf '{"type":"file","path":"%s","sha":"%s"}\n' "$workflow" "$blob"
    ;;
  *) exit 24 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(github), 0o700); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "output")
	cmd := exec.CommandContext(t.Context(), "bash", "-c", run)
	cmd.Env = append(os.Environ(),
		"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GITHUB_REPOSITORY=devantler-tech/platform",
		"GITHUB_REF=refs/heads/main",
		"GITHUB_SHA="+original,
		"GITHUB_WORKFLOW_REF=devantler-tech/platform/"+workflow+"@refs/heads/main",
		"GITHUB_WORKFLOW_SHA="+original,
		"GITHUB_OUTPUT="+out,
		"GITHUB_STEP_SUMMARY="+filepath.Join(dir, "summary"),
		"SELECTED_SHA="+current,
		"SCENARIO="+scenario,
	)
	err := cmd.Run()
	result, readErr := os.ReadFile(out)
	if readErr != nil && !os.IsNotExist(readErr) {
		t.Fatal(readErr)
	}
	return string(result), err
}
