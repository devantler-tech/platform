package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
)

func TestScheduledMailDriftRefusesUnconfirmedAccess(t *testing.T) {
	env := map[string]string{
		"GITHUB_REPOSITORY":       "devantler-tech/platform",
		"GITHUB_EVENT_NAME":       "workflow_dispatch",
		"GITHUB_REF":              "refs/heads/main",
		"GITHUB_RUN_ATTEMPT":      "1",
		"GITHUB_ACTOR":            "devantler",
		"GITHUB_TRIGGERING_ACTOR": "devantler",
		"RUNNER_ENVIRONMENT":      "github-hosted",
		"GITHUB_WORKFLOW_REF":     "devantler-tech/platform/.github/workflows/verify-scheduled-mail-drift.yaml@refs/heads/main",
		"PROD_OPERATION":          driftOperation,
		"PROD_OPERATION_CONFIRM":  driftOperation,
		"GITHUB_RUN_ID":           "123456789",
	}
	for _, trial := range []struct {
		name, change, value, key string
		wantCode                 int
		wantOutput               string
	}{
		{name: "unauthorized actor", change: "GITHUB_TRIGGERING_ACTOR", value: "different",
			key: "API_test_writer_fixture_only", wantCode: 3, wantOutput: "stage=dispatch-or-writer-key"},
		{name: "different workflow", change: "GITHUB_WORKFLOW_REF", value: "elsewhere",
			key: "API_test_writer_fixture_only", wantCode: 3, wantOutput: "stage=dispatch-or-writer-key"},
		{name: "second attempt", change: "GITHUB_RUN_ATTEMPT", value: "2",
			key: "API_test_writer_fixture_only", wantCode: 3, wantOutput: "stage=dispatch-or-writer-key"},
		{name: "malformed writer", key: "malformed", wantCode: 3, wantOutput: "stage=dispatch-or-writer-key"},
		{name: "pod writer outside the window", wantCode: 1, wantOutput: "outside the safe lead time"},
		{name: "outside the window", key: "API_test_writer_fixture_only", wantCode: 1, wantOutput: "outside the safe lead time"},
	} {
		t.Run(trial.name, func(t *testing.T) {
			lookup := func(name string) string {
				if trial.change == name {
					return trial.value
				}
				return env[name]
			}
			run := func(context.Context, ...string) ([]byte, error) {
				t.Fatal("refused dispatch called Kubernetes")
				return nil, nil
			}
			var output bytes.Buffer
			key := []byte(trial.key)
			code := runDriftEntry(t.Context(), lookup, key, run, nil, nil, func() time.Time {
				return time.Date(2026, 12, 6, 2, 20, 0, 0, time.UTC)
			}, &output)
			if code != trial.wantCode || !strings.Contains(output.String(), trial.wantOutput) ||
				strings.Contains(output.String(), "API_") || !bytes.Equal(key, make([]byte, len(key))) {
				t.Fatalf("unexpected refusal code=%d output=%q", code, &output)
			}
		})
	}
}
