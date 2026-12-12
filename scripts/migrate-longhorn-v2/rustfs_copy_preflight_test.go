package main

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
)

func TestRustFSCopyPreflightBindsTheSuccessfulFirstStage(t *testing.T) {
	stage := rustFSDetachedCopyFixture()
	stage.AttemptDispatchSource = strings.Repeat("d", 40)
	runID, err := strconv.ParseInt(stage.AttemptRun, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	journal, err := stage.object()
	if err != nil {
		t.Fatal(err)
	}
	valueObject(journal, "metadata")["uid"] = rustFSFixtureUID(15)
	valueObject(journal, "metadata")["resourceVersion"] = "1"
	source := strings.Repeat("c", 40)
	first := finishedMigrationRun{
		ID: runID, Status: "completed", Conclusion: "success", Source: stage.AttemptDispatchSource,
		Branch: "main", Event: "workflow_dispatch", Attempt: 1, Path: ".github/workflows/prepare-longhorn-v2-node.yaml",
	}
	rejectedRerun := first
	rejectedRerun.Attempt, rejectedRerun.Conclusion = 2, "failure"
	activeRerun := rejectedRerun
	activeRerun.Status = "in_progress"
	failedFirst := first
	failedFirst.Conclusion = "failure"
	foreignFirst := first
	foreignFirst.Source = stage.AttemptSource
	foreignLatest := rejectedRerun
	foreignLatest.Source = stage.AttemptSource

	tests := []struct {
		name          string
		latest, first finishedMigrationRun
		readFirst     bool
		observeSource bool
	}{
		{"original success", first, first, false, true},
		{"rejected rerun after success", rejectedRerun, first, true, true},
		{"rerun still active", activeRerun, first, false, false},
		{"first attempt failed", rejectedRerun, failedFirst, true, false},
		{"first attempt from the runtime SHA", rejectedRerun, foreignFirst, true, false},
		{"latest attempt from the runtime SHA", foreignLatest, first, false, false},
	}
	for _, trial := range tests {
		t.Run(trial.name, func(t *testing.T) {
			observed, readFirst := false, false
			stop := errors.New("stop at the source observation")
			endpoint := "repos/devantler-tech/platform/actions/runs/" + stage.AttemptRun
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if data != nil {
					t.Fatal("preflight attempted a write")
				}
				switch program + " " + strings.Join(args, " ") {
				case "git ls-remote --exit-code https://github.com/devantler-tech/platform.git refs/heads/main":
					return []byte(source + "\trefs/heads/main\n"), nil
				case "kubectl --context=admin@prod --request-timeout=20s get configmap " + rustFSStageRecordName + " --output=json --namespace=longhorn-system":
					return json.Marshal(journal)
				case "gh api " + endpoint:
					return json.Marshal(trial.latest)
				case "gh api " + endpoint + "/attempts/1":
					readFirst = true
					return json.Marshal(trial.first)
				case "kubectl --context=admin@prod --request-timeout=20s get helmrelease substrate --output=json --namespace=ate-system":
					observed = true
					return nil, stop
				}
				t.Fatalf("unexpected preflight request: %s %v", program, args)
				return nil, nil
			}}
			_, err := c.readRustFSCopyPreflight(t.Context(), stage.AttemptRun, "12345678907", source)
			if err == nil || observed != trial.observeSource || readFirst != trial.readFirst {
				t.Fatalf("observed = %t, read first = %t, error = %v", observed, readFirst, err)
			}
		})
	}
}
