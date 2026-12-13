package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestActualBudgetResidualWorkflowEntry(t *testing.T) {
	const testEntry = "ACTUAL_BUDGET_RESIDUAL_TEST_ENTRY"
	if os.Getenv(testEntry) == "1" {
		os.Args = os.Args[:1]
		main()
		return
	}

	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, ref, want string
	}{
		{"protected workflow reaches the source check", "refs/heads/main", "the reviewed source is no longer current main"},
		{"branch workflow is rejected before the source check", "refs/heads/feature", "the confirmed first-attempt main workflow is required"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), binary, "-test.run=^TestActualBudgetResidualWorkflowEntry$")
			cmd.Dir = t.TempDir()
			cmd.Env = []string{
				"PATH=" + t.TempDir(), testEntry + "=1",
				"GITHUB_ACTIONS=true", "GITHUB_EVENT_NAME=workflow_dispatch", "GITHUB_REF=" + test.ref,
				"GITHUB_REPOSITORY=devantler-tech/platform", "GITHUB_RUN_ATTEMPT=1",
				"RUNNER_ENVIRONMENT=github-hosted",
				"GITHUB_WORKFLOW_REF=devantler-tech/platform/.github/workflows/prepare-longhorn-v2-node.yaml@refs/heads/main",
				"GITHUB_SHA=" + strings.Repeat("a", 40), "GITHUB_RUN_ID=402",
				"LONGHORN_V2_OPERATION=" + observeActualBudgetResidualOperation,
				"LONGHORN_V2_CONFIRM=" + observeActualBudgetResidualOperation + ":401:" + strings.Repeat("b", 40),
			}
			if coverDir := os.Getenv("GOCOVERDIR"); coverDir != "" {
				cmd.Env = append(cmd.Env, "GOCOVERDIR="+coverDir)
			}
			log, err := cmd.CombinedOutput()
			if err == nil || strings.TrimSpace(string(log)) != test.want {
				t.Fatalf("entrypoint output = %q, err = %v, want %q and nonzero exit", log, err, test.want)
			}
		})
	}
}
