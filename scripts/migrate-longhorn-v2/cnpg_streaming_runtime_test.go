package main

import (
	"context"
	"slices"
	"strings"
	"testing"
)

func TestCNPGStreamingRuntimeRefusesIncompleteOrStaleBinding(t *testing.T) {
	const selected = "0123456789abcdef0123456789abcdef01234567"
	const previous = "76543210fedcba9876543210fedcba9876543210"
	gitArgs := []string{"ls-remote", "--exit-code", "https://github.com/devantler-tech/platform.git", "refs/heads/main"}
	for _, trial := range []struct {
		name, source, digest, remote string
		wantReads                    int
	}{
		{"missing reviewed source", "", "sha256:" + strings.Repeat("a", 64), selected, 0},
		{"missing authenticated artifact", selected, "", selected, 0},
		{"malformed artifact", selected, previous, selected, 0},
		{"selected source no longer current", selected, "sha256:" + strings.Repeat("a", 64), previous, 1},
	} {
		t.Run(trial.name, func(t *testing.T) {
			reads := 0
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if program != "git" || data != nil || !slices.Equal(args, gitArgs) {
					t.Fatal("an incomplete runtime binding proceeded beyond the source check")
				}
				reads++
				return []byte(trial.remote + "\trefs/heads/main\n"), nil
			}}
			env := map[string]string{
				"GITHUB_RUN_ID": "12345678901", "LONGHORN_CNPG_STREAM_SOURCE": trial.source, "LONGHORN_CNPG_STREAM_DIGEST": trial.digest,
			}
			returned, err := verifiedCNPGStreamingExecutionSource(t.Context(), c, func(key string) string { return env[key] })
			if err == nil || returned != "" || reads != trial.wantReads {
				t.Fatalf("unexpected verdict for incomplete runtime identity: reads=%d, error=%v", reads, err)
			}
		})
	}
}
