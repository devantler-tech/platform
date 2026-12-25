package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const retirementProofDirectory = "../testdata/longhorn-admission/retirement"

// retirementProof is the proof program. Several tests run it, so it is built only once.
var retirementProof struct {
	once      sync.Once
	directory string
	binary    string
	err       error
}

func TestMain(m *testing.M) {
	code := m.Run()
	if retirementProof.directory != "" {
		_ = os.RemoveAll(retirementProof.directory)
	}
	os.Exit(code)
}

func buildNativeRetirementProof(t *testing.T) string {
	t.Helper()
	retirementProof.once.Do(func() {
		retirementProof.err = compileNativeRetirementProof()
	})
	if retirementProof.err != nil {
		t.Fatal(retirementProof.err)
	}
	return retirementProof.binary
}

func compileNativeRetirementProof() error {
	directory, err := os.MkdirTemp("", "retirement-proof-")
	if err != nil {
		return err
	}
	retirementProof.directory = directory
	retirementProof.binary = filepath.Join(directory, "retirement-proof.test")
	// The cold-cache build includes dependency downloads. Keep it outside the
	// execution budget, within the root Go job's 20-minute test timeout.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, "go", "test", "-c", "-mod=readonly", "-o", retirementProof.binary, ".")
	command.Dir = retirementProofDirectory
	command.WaitDelay = 10 * time.Second
	if output, err := command.CombinedOutput(); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("native retirement proof build timed out while fetching or compiling dependencies: %w\n%s", ctx.Err(), output)
		}
		return fmt.Errorf("native retirement proof build failed: %w\n%s", err, output)
	}
	return nil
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
