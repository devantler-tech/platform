package main

import (
	"strings"
	"testing"
)

func TestCNPGProofRetirementBindsTheProtectedOperationAndDatabase(t *testing.T) {
	const target = "umami-db"
	digest := strings.Repeat("a", 64)
	for _, trial := range []struct {
		name, operation, confirmation, key, override string
		want                                         bool
	}{
		{name: "observer", operation: observeCNPGProofRetirementOperation, confirmation: observeCNPGProofRetirementOperation + ":" + target, want: true},
		{name: "retirement", operation: retireCNPGProofOperation, confirmation: retireCNPGProofOperation + ":" + target + ":" + digest, want: true},
		{name: "retirement without digest", operation: retireCNPGProofOperation, confirmation: retireCNPGProofOperation + ":" + target},
		{name: "observer confirmation to retire", operation: retireCNPGProofOperation, confirmation: observeCNPGProofRetirementOperation + ":" + target},
		{name: "other database", operation: retireCNPGProofOperation, confirmation: retireCNPGProofOperation + ":wedding-db:" + digest},
		{name: "node scope", operation: retireCNPGProofOperation, confirmation: retireCNPGProofOperation + ":" + target + ":" + digest, key: "LONGHORN_V2_NODE", override: "prod-worker-1"},
		{name: "retry", operation: retireCNPGProofOperation, confirmation: retireCNPGProofOperation + ":" + target + ":" + digest, key: "GITHUB_RUN_ATTEMPT", override: "2"},
		{name: "wrong workflow", operation: retireCNPGProofOperation, confirmation: retireCNPGProofOperation + ":" + target + ":" + digest, key: "GITHUB_WORKFLOW_REF", override: "devantler-tech/platform/.github/workflows/ci.yaml@refs/heads/main"},
	} {
		t.Run(trial.name, func(t *testing.T) {
			env := map[string]string{
				"GITHUB_ACTIONS": "true", "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REF": "refs/heads/main",
				"GITHUB_REPOSITORY": "devantler-tech/platform", "GITHUB_RUN_ATTEMPT": "1", "RUNNER_ENVIRONMENT": "github-hosted",
				"GITHUB_WORKFLOW_REF": "devantler-tech/platform/.github/workflows/prepare-longhorn-v2-node.yaml@refs/heads/main",
				"GITHUB_SHA":          strings.Repeat("a", 40), "GITHUB_RUN_ID": "123",
				"LONGHORN_V2_CONFIRM": trial.confirmation, "LONGHORN_V2_OPERATION": trial.operation, "LONGHORN_V2_DATABASE": target,
			}
			if trial.key != "" {
				env[trial.key] = trial.override
			}
			db, confirmed, err := authorizeCNPGProofRetirement(func(key string) string { return env[key] }, trial.operation)
			if (err == nil) != trial.want || trial.want && (db != target || (confirmed == digest) != (trial.operation == retireCNPGProofOperation)) {
				t.Fatalf("unexpected authorization result: %v", err)
			}
		})
	}
}
