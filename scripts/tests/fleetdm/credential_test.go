package fleetdm

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func assertFleetCacheGeneration(t *testing.T, server, capture renderedContainer, script string, mysqlActive bool) {
	t.Helper()
	command := []string{"/bin/sh", "/fleet-cache-config/credential.sh"}
	if capture.Image != server.Image || !slices.Equal(capture.Command, command) {
		t.Fatal("the capture and server must use the same Fleet image and script")
	}
	serverLaunch := append(slices.Clone(server.Command), server.Args...)
	if mysqlActive && len(server.Args) >= 2 {
		serverLaunch = server.Args[2:]
	}
	if capture.TerminationMessagePolicy != "File" ||
		!slices.Equal(capture.Args, []string{"capture", "/fleet-cache-session", "/fleet-cache-source", "/dev/termination-log"}) ||
		!slices.Equal(serverLaunch, []string{"/bin/sh", "/fleet-cache-config/credential.sh", "serve", "/fleet-cache-session", "/usr/bin/fleet", "serve"}) {
		t.Fatal("expected the generation receipt and the normal Fleet server entry point")
	}
	for _, env := range server.Env {
		if env.Name == "FLEET_REDIS_PASSWORD" {
			t.Fatal("the server must get its password from the same snapshot as the generation receipt")
		}
	}
	var sourceMounted, snapshotWritable, snapshotReadOnly bool
	for _, mount := range capture.VolumeMounts {
		sourceMounted = sourceMounted || (mount.Name == "cache-credential-source" && mount.MountPath == "/fleet-cache-source" && mount.ReadOnly)
		snapshotWritable = snapshotWritable || (mount.Name == "cache-credential-snapshot" && mount.MountPath == "/fleet-cache-session" && !mount.ReadOnly)
	}
	for _, mount := range server.VolumeMounts {
		if mount.Name == "cache-credential-source" {
			t.Fatal("the server must read only its startup snapshot")
		}
		snapshotReadOnly = snapshotReadOnly || (mount.Name == "cache-credential-snapshot" && mount.MountPath == "/fleet-cache-session" && mount.ReadOnly)
	}
	if !sourceMounted || !snapshotWritable || !snapshotReadOnly {
		t.Fatal("the source projection and startup snapshot are mounted incorrectly")
	}
	assertCacheCredentialScript(t, script)
}

func assertCacheCredentialScript(t *testing.T, script string) {
	t.Helper()
	const primary = "current fixture password\n"
	const successor = "new fixture password"
	generation := strings.Repeat("a", 32)
	for _, test := range []struct {
		name, generation, receipt, failure string
	}{
		{name: "versioned credential", generation: generation, receipt: generation},
		{name: "restored legacy credential", receipt: "legacy"},
		{name: "invalid receipt input", generation: generation + "\nforged", failure: "Invalid Fleet cache generation"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			entrypoint := filepath.Join(dir, "credential.sh")
			receipt := filepath.Join(dir, "termination-log")
			writeFixture(t, entrypoint, script, 0o600)
			publishProjection(t, dir, "..2026-active", primary, "", false)
			if test.generation != "" {
				writeFixture(t, filepath.Join(dir, "..2026-active", "redis-generation"), test.generation, 0o600)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			output, err := exec.CommandContext(ctx, "/bin/sh", entrypoint, "capture", dir, dir, receipt).CombinedOutput()
			if test.failure != "" {
				if err == nil || !strings.Contains(string(output), test.failure) {
					t.Fatalf("expected generation validation to fail: %v: %s", err, output)
				}
				return
			}
			if err != nil {
				t.Fatalf("credential capture failed: %v: %s", err, output)
			}
			message, err := os.ReadFile(receipt)
			if err != nil || string(message) != "fleet-valkey-generation="+test.receipt+"\n" {
				t.Fatal("the receipt must contain only the captured generation identifier")
			}
			publishProjection(t, dir, "..2026-successor", successor, "", false)
			started, err := exec.CommandContext(ctx, "/bin/sh", entrypoint, "serve", dir, "/bin/sh", "-c", `printf '%s' "$FLEET_REDIS_PASSWORD"`).Output()
			if err != nil || string(started) != primary {
				t.Fatal("the server did not start with the snapshotted password after the projection moved")
			}
		})
	}
}
