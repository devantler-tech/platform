package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestHistoricalRootStageResumesOnlyItsStoppedAllocation(t *testing.T) {
	const previousRun = "12345"
	const currentRun = "34567"
	previousSource := strings.Repeat("a", 40)
	currentSource := strings.Repeat("b", 40)
	a, err := newReleasedV1ArchiveAssets(previousRun, previousSource, historicalRootArchiveWorker, historicalRootArchiveCapacity)
	if err != nil {
		t.Fatal(err)
	}
	proof := historicalRootArchiveProof{Run: "45678", Source: previousSource, Job: "56789", Digest: strings.Repeat("c", 64)}
	proof.Binding = historicalCommitment(historicalRootLookup, historicalRootPlan, proof.Run, proof.Source, proof.Job, proof.Digest)
	for _, trial := range []struct {
		name        string
		change      func(intent, workflow object)
		reject      bool
		noIntent    bool
		changedCode bool
	}{
		{name: "allocates when no intent exists", noIntent: true},
		{name: "retains the failed run's namespace and owner"},
		{name: "cancelled", change: func(_, workflow object) { workflow["conclusion"] = "cancelled" }},
		{name: "still running", change: func(_, workflow object) { workflow["status"] = "in_progress" }, reject: true},
		{name: "already successful", change: func(_, workflow object) { workflow["conclusion"] = "success" }, reject: true},
		{name: "rerun", change: func(_, workflow object) { workflow["run_attempt"] = 2 }, reject: true},
		{name: "different workflow", change: func(_, workflow object) { workflow["path"] = historicalRootWorkflow }, reject: true},
		{name: "different digest", change: func(intent, _ object) { valueObject(intent, "data")["digest"] = strings.Repeat("d", 64) }, reject: true},
		{name: "changed archive code", changedCode: true, reject: true},
	} {
		t.Run(trial.name, func(t *testing.T) {
			intent := historicalRootArchiveIntent(a, proof)
			valueObject(intent, "metadata")["uid"] = "11111111-1111-4111-8111-111111111111"
			valueObject(intent, "metadata")["resourceVersion"] = "42"
			workflow := object{
				"id": 12345, "status": "completed", "conclusion": "failure", "head_sha": previousSource,
				"head_branch": "main", "event": "workflow_dispatch", "run_attempt": 1, "path": historicalRootArchiveWorkflow,
			}
			if trial.change != nil {
				trial.change(intent, workflow)
			}
			c := client{context: "admin@prod", run: func(_ context.Context, _ []byte, program string, args ...string) ([]byte, error) {
				switch {
				case program == "kubectl" && slices.Equal(args, []string{
					"--context=admin@prod", "--request-timeout=20s", "get", "configmap", historicalRootArchiveIntentName,
					"--output=json", "--namespace=" + historicalRootArchiveSystem, "--ignore-not-found",
				}):
					if trial.noIntent {
						return nil, nil
					}
					return json.Marshal(intent)
				case program == "gh" && slices.Equal(args, []string{"api", "repos/devantler-tech/platform/actions/runs/" + previousRun}):
					return json.Marshal(workflow)
				case program == "gh" && slices.Equal(args, []string{"api", "repos/devantler-tech/platform/commits/" + previousSource}):
					return json.Marshal(object{"sha": previousSource, "commit": object{
						"verification": object{"verified": true, "reason": "valid"},
					}})
				case program == "git" && slices.Equal(args, []string{"rev-list", "--first-parent", currentSource}):
					return []byte(currentSource + "\n" + previousSource + "\n"), nil
				case program == "git" && len(args) > 6 && slices.Equal(args[:6], []string{"diff", "--quiet", "--no-ext-diff", previousSource, currentSource, "--"}):
					if trial.changedCode {
						return nil, errors.New("archive code changed")
					}
					return nil, nil
				default:
					t.Fatalf("unexpected command %s %v", program, args)
					return nil, nil
				}
			}}
			got, received, err := readHistoricalRootStageAllocation(t.Context(), c, currentRun, currentSource, proof)
			switch {
			case trial.reject:
				if err == nil || received != nil {
					t.Fatal("foreign, already completed or live allocation admitted")
				}
			case trial.noIntent:
				if err != nil || received != nil || got.run != currentRun || got.source != currentSource {
					t.Fatalf("new allocation = %+v, err = %v", got, err)
				}
			default:
				if err != nil || got != a || benchmarkIdentity(received) != benchmarkIdentity(intent) {
					t.Fatalf("resumed allocation = %+v, err = %v", got, err)
				}
			}
		})
	}
}
