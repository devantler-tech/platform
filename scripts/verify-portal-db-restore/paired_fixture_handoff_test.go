package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestPairedFixtureHandoffAcceptsGitHubAppInstallationTokens(t *testing.T) {
	tests := []struct {
		name  string
		token string
		stage string
	}{
		{"legacy installation", "ghs_" + strings.Repeat("a", 36), "identity"},
		{"stateless installation", "ghs_12345_" + strings.Repeat("a", 160) + "." + strings.Repeat("b", 160) + "." + strings.Repeat("c", 160) + "-_test", "identity"},
		{"personal access token", "ghp_" + strings.Repeat("a", 36), "broker-token"},
		{"line break", "ghs_" + strings.Repeat("a", 36) + "\r\n", "broker-token"},
		{"space", "ghs_" + strings.Repeat("a", 36) + " b", "broker-token"},
		{"empty token", "", "broker-token"},
		{"oversized token", "ghs_" + strings.Repeat("a", 1024), "broker-token"},
	}
	tools := t.TempDir()
	// This stub stops accepted requests before any network call.
	if err := os.WriteFile(filepath.Join(tools, "age-keygen"), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), "bash", "../prepare-paired-portal-rehearsal-session.sh", "request")
			cmd.Env = []string{
				"PATH=" + tools + ":/usr/bin:/bin",
				"RUNNER_TEMP=" + t.TempDir(),
				"RUNNER_ENVIRONMENT=github-hosted",
				"GITHUB_EVENT_NAME=workflow_dispatch",
				"GITHUB_REPOSITORY=devantler-tech/platform",
				"GITHUB_REF=refs/heads/main",
				"GITHUB_REF_PROTECTED=true",
				"GITHUB_WORKFLOW_REF=devantler-tech/platform/.github/workflows/verify-paired-portal-restore-fixture.yaml@refs/heads/main",
				"GITHUB_RUN_ATTEMPT=1",
				"GITHUB_SHA=" + strings.Repeat("a", 40),
				"GITHUB_RUN_ID=1234567890",
				"PORTAL_PAIRED_JOURNAL_BUCKET_SCOPE=" + strings.Repeat("b", 64),
				"PORTAL_PAIRED_JOURNAL_CONTROL_SCOPE=" + strings.Repeat("c", 64),
				"GH_TOKEN=" + test.token,
			}
			output, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 2 {
				t.Fatalf("expected the rehearsal to stop with exit code 2, got %v", err)
			}
			want := "PORTAL_REHEARSAL_HANDOFF=UNVERIFIED stage=" + test.stage
			if strings.TrimSpace(string(output)) != want {
				t.Errorf("expected only the %s stage marker", test.stage)
			}
		})
	}
}
