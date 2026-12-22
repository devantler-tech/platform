package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const retirementProofDirectory = "../testdata/longhorn-admission/retirement"

func buildNativeRetirementProof(t *testing.T) string {
	t.Helper()
	// The cold-cache build includes dependency downloads. Keep it outside the
	// execution budget, within the root Go job's 20-minute test timeout.
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Minute)
	defer cancel()
	binary := filepath.Join(t.TempDir(), "retirement-proof.test")
	command := exec.CommandContext(ctx, "go", "test", "-c", "-mod=readonly", "-o", binary, ".")
	command.Dir = retirementProofDirectory
	command.WaitDelay = 10 * time.Second
	if output, err := command.CombinedOutput(); err != nil {
		if ctx.Err() != nil {
			t.Fatalf("native retirement proof build timed out while fetching or compiling dependencies: %v\n%s", ctx.Err(), output)
		}
		t.Fatalf("native retirement proof build failed: %v\n%s", err, output)
	}
	return binary
}

func runNativeRetirementProof(t *testing.T, binary, fixtureEnv, testName string) ([]byte, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	args := []string{"-test.v", "-test.count=1", "-test.timeout=2m"}
	if testName != "" {
		args = append(args, "-test.run=^"+testName+"$")
	}
	command := exec.CommandContext(ctx, binary, args...)
	command.Dir = retirementProofDirectory
	command.WaitDelay = 10 * time.Second
	command.Env = append(os.Environ(), fixtureEnv)
	output, err := command.CombinedOutput()
	if ctx.Err() != nil {
		return output, fmt.Errorf("native retirement proof execution exceeded its deadline: %w", ctx.Err())
	}
	if err == nil && testName != "" && !strings.Contains(string(output), "--- PASS: "+testName+" (") {
		return output, fmt.Errorf("native retirement proof did not complete %s", testName)
	}
	return output, err
}
