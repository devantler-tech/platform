package main

import (
	"maps"
	"strings"
	"testing"
)

func TestHistoricalRootArchiveAuthorization(t *testing.T) {
	proofRun, proofSource := "12345", strings.Repeat("a", 40)
	artifact := "sha256:" + strings.Repeat("b", 64)
	env := map[string]string{
		"GITHUB_ACTIONS": "true", "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REF": "refs/heads/main",
		"GITHUB_REPOSITORY": "devantler-tech/platform", "GITHUB_RUN_ATTEMPT": "1", "RUNNER_ENVIRONMENT": "github-hosted",
		"GITHUB_WORKFLOW_REF": "devantler-tech/platform/" + historicalRootArchiveWorkflow + "@refs/heads/main",
		"GITHUB_SHA":          strings.Repeat("c", 40), "GITHUB_RUN_ID": "67890",
		"LONGHORN_V2_OPERATION":             stageHistoricalRootOperation,
		"LONGHORN_V2_CONFIRM":               stageHistoricalRootOperation + ":" + proofRun + ":" + proofSource,
		"LONGHORN_HISTORICAL_ROOT_ARTIFACT": artifact,
	}
	get := func(key string) string { return env[key] }
	want := historicalRootArchiveInput{Run: proofRun, Source: proofSource, Artifact: artifact}
	if input, err := authorizeHistoricalRootArchive(get, stageHistoricalRootOperation); err != nil || input != want {
		t.Fatalf("confirmed scope rejected: %v", err)
	}
	publish := maps.Clone(env)
	publish["LONGHORN_V2_OPERATION"] = publishHistoricalRootOperation
	publish["LONGHORN_V2_CONFIRM"] = publishHistoricalRootOperation + ":" + proofRun + ":" + proofSource
	publishEnv := func(key string) string { return publish[key] }
	if input, err := authorizeHistoricalRootArchive(publishEnv, publishHistoricalRootOperation); err != nil || input != want {
		t.Fatalf("confirmed publication rejected: %v", err)
	}
	if _, err := authorizeHistoricalRootArchive(publishEnv, stageHistoricalRootOperation); err == nil {
		t.Fatal("publication confirmation admitted snapshot staging")
	}
	restore := maps.Clone(env)
	restore["LONGHORN_V2_OPERATION"] = restoreHistoricalRootOperation
	restore["LONGHORN_V2_CONFIRM"] = restoreHistoricalRootOperation + ":" + proofRun + ":" + proofSource
	restoreEnv := func(key string) string { return restore[key] }
	if _, err := authorizeHistoricalRootArchive(restoreEnv, restoreHistoricalRootOperation); err == nil {
		t.Fatal("restore reached allocation without the provider admission credential")
	}
	restore["HCLOUD_TOKEN"] = "synthetic-provider-reader"
	if got, err := authorizeHistoricalRootArchive(restoreEnv, restoreHistoricalRootOperation); err != nil || got != want {
		t.Fatal("the confirmed restore did not reach admission with the provider reader", err)
	}
	for _, invalid := range []struct{ key, value string }{
		{"GITHUB_WORKFLOW_REF", "devantler-tech/platform/" + historicalRootWorkflow + "@refs/heads/main"},
		{"GITHUB_REF", "refs/heads/draft"},
		{"GITHUB_RUN_ATTEMPT", "2"},
		{"GITHUB_RUN_ID", proofRun},
		{"LONGHORN_V2_NODE", "another-worker"},
		{"LONGHORN_HISTORICAL_ROOT_ARTIFACT", "latest"},
		{"LONGHORN_V2_CONFIRM", stageHistoricalRootOperation + ":0:" + proofSource},
		{"LONGHORN_V2_CONFIRM", stageHistoricalRootOperation + ":" + proofRun + ":" + proofSource + ":extra"},
	} {
		t.Run(invalid.key+"/"+invalid.value, func(t *testing.T) {
			changed := maps.Clone(env)
			changed[invalid.key] = invalid.value
			input, err := authorizeHistoricalRootArchive(func(key string) string { return changed[key] }, stageHistoricalRootOperation)
			if err == nil || input != (historicalRootArchiveInput{}) {
				t.Fatal("invalid archive dispatch was accepted")
			}
		})
	}
}
