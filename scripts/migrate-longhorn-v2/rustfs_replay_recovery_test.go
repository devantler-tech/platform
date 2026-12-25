package main

import (
	"strings"
	"testing"
)

func TestRustFSReplayRecoveryRequiresTheExactPriorAttempt(t *testing.T) {
	run := "12345678901"
	source, confirmation := strings.Repeat("a", 40), strings.Repeat("b", 64)
	raw := rustFSReplayRecoveryOperation + ":" + run + ":" + source + ":" + confirmation
	for _, trial := range []struct{ field, candidate string }{
		{},
		{"GITHUB_RUN_ID", run},
		{"GITHUB_RUN_ATTEMPT", "2"},
		{"GITHUB_REF", "refs/heads/topic"},
		{"LONGHORN_V2_CONFIRM", raw + ":extra"},
		{"LONGHORN_V2_CONFIRM", strings.Replace(raw, source, source[:7], 1)},
		{"LONGHORN_V2_CONFIRM", strings.Replace(raw, confirmation, confirmation[:7], 1)},
		{"LONGHORN_V2_CONFIRM", strings.Replace(raw, run, "0"+run, 1)},
		{"LONGHORN_V2_OPERATION", rustFSReplayOperation},
		{"LONGHORN_V2_NODE", "prod-worker-1"},
	} {
		t.Run(trial.field+"_"+trial.candidate, func(t *testing.T) {
			env := map[string]string{
				"GITHUB_ACTIONS": "true", "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REF": "refs/heads/main",
				"GITHUB_REPOSITORY": "devantler-tech/platform", "GITHUB_RUN_ATTEMPT": "1", "RUNNER_ENVIRONMENT": "github-hosted",
				"GITHUB_WORKFLOW_REF": "devantler-tech/platform/.github/workflows/prepare-longhorn-v2-node.yaml@refs/heads/main",
				"GITHUB_SHA":          strings.Repeat("c", 40), "GITHUB_RUN_ID": "12345678902",
				"LONGHORN_V2_OPERATION": rustFSReplayRecoveryOperation, "LONGHORN_V2_CONFIRM": raw,
			}
			if trial.field != "" {
				env[trial.field] = trial.candidate
			}
			request, err := authorizeRustFSReplayRecovery(func(key string) string { return env[key] })
			if trial.field == "" {
				if err != nil || request != (rustFSReplayRecovery{Run: run, Source: source, Confirmation: confirmation}) {
					t.Fatalf("the exact recovery confirmation was refused: %v", err)
				}
			} else if err == nil {
				t.Fatal("a different recovery scope was authorized")
			}
		})
	}
}
