package main

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
)

const loopbackProbeStarted = "WEDDING_STANDBY_TEST_LOOPBACK_PROBE_STARTED"

func newLoopbackProbeCommand(ctx context.Context) *exec.Cmd {
	script := "printf '%s\\n' '" + loopbackProbeStarted + "' >&2\n" + metricsRequest
	bash := []string{"/bin/bash", "--noprofile", "--norc", "-p", "-c", script}
	if os.Getenv("WEDDING_REPAIR_OPERAND_TEST") == "true" {
		// Host networking lets the pinned database image reach this local fixture.
		args := []string{
			"run", "--rm", "--network=host", "--entrypoint=/usr/bin/timeout",
			"ghcr.io/cloudnative-pg/postgresql@sha256:42708a75345b7a48fdd9257b071830783a97fd228529196b6313187a7198e185",
			"--kill-after=2s", "10s",
		}
		return exec.CommandContext(ctx, "docker", append(args, bash...)...)
	}
	cmd := exec.CommandContext(ctx, bash[0], bash[1:]...)
	cmd.Env = append(os.Environ(), "BASH_ENV=/no-such-startup-script")
	return cmd
}

func loopbackProbeFailurePhase(stderr string, requestReceived bool) string {
	if requestReceived {
		return "after HTTP receipt"
	}
	for line := range strings.SplitSeq(stderr, "\n") {
		if line == loopbackProbeStarted {
			return "before HTTP receipt"
		}
	}
	return "before command startup marker"
}

func TestLoopbackProbeFailurePhase(t *testing.T) {
	for _, tt := range []struct {
		name            string
		stderr          string
		requestReceived bool
		want            string
	}{
		{name: "empty stderr", want: "before command startup marker"},
		{name: "Docker error", stderr: "docker: container startup failed\n", want: "before command startup marker"},
		{name: "marker in other output", stderr: "docker: " + loopbackProbeStarted + " was not emitted\n", want: "before command startup marker"},
		{name: "probe started", stderr: "Docker warning\n" + loopbackProbeStarted + "\nBash error\n", want: "before HTTP receipt"},
		{name: "request received", stderr: loopbackProbeStarted + "\n", requestReceived: true, want: "after HTTP receipt"},
		{name: "request received without marker", requestReceived: true, want: "after HTTP receipt"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := loopbackProbeFailurePhase(tt.stderr, tt.requestReceived); got != tt.want {
				t.Errorf("phase = %q, want %q", got, tt.want)
			}
		})
	}
}
