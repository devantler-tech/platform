package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Independent inventory of production installation workflows.
var workflowPinFixtures = []string{
	".github/workflows/ci.yaml", ".github/workflows/cd.yaml", ".github/actions/deploy-prod/action.yml",
	".github/workflows/validate-main.yaml", ".github/workflows/dr-rebuild.yaml",
	".github/workflows/resize-control-planes.yaml",
}

// A new installation workflow must enter the independently exercised caller
// inventory; otherwise every existing fixture could pass while it was omitted.
// Discovery only asks whether an explicit pin key occurs. Unrelated workflow
// aliases are valid; strict ambiguity checks still apply to actual pin callers.
func hasWorkflowPin(data []byte) (bool, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var walk func(*yaml.Node) bool
	walk = func(node *yaml.Node) bool {
		if node.Kind == yaml.MappingNode {
			for i := 0; i+1 < len(node.Content); i += 2 {
				if node.Content[i].Value == "KSAIL_VERSION" {
					return true
				}
			}
		}
		// Content represents the written document, not an alias target. Never
		// follow Alias pointers, which could be cyclic.
		for _, child := range node.Content {
			if walk(child) {
				return true
			}
		}
		return false
	}
	found := false
	for {
		var document yaml.Node
		if err := decoder.Decode(&document); err != nil {
			if errors.Is(err, io.EOF) {
				return found, nil
			}
			return false, err
		}
		found = walk(&document) || found
	}
}

func discoverWorkflowPins(root string) (map[string]bool, error) {
	seen := map[string]bool{}
	for _, directory := range []string{".github/workflows", ".github/actions"} {
		err := filepath.WalkDir(filepath.Join(root, directory), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || filepath.Ext(path) != ".yaml" && filepath.Ext(path) != ".yml" {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			caller, err := hasWorkflowPin(data)
			if err != nil {
				return fmt.Errorf("unreadable workflow inventory: %w", err)
			}
			if !caller {
				return nil
			}
			if _, err := verifyPins(data); err != nil {
				return fmt.Errorf("unreadable workflow pin inventory: %w", err)
			}
			relative, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			seen[filepath.ToSlash(relative)] = true
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return seen, nil
}

func TestInventoryAllowsUnrelatedAnchoredWorkflow(t *testing.T) {
	root := t.TempDir()
	directory := filepath.Join(root, ".github", "workflows")
	for _, path := range []string{directory, filepath.Join(root, ".github", "actions")} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for name, data := range map[string][]byte{
		"caller.yaml":    pin("7.195.0"),
		"unrelated.yaml": []byte("env: &shared\n  EXAMPLE: safe\njobs:\n  first:\n    env: *shared\n"),
	} {
		if err := os.WriteFile(filepath.Join(directory, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	seen, err := discoverWorkflowPins(root)
	if err != nil || len(seen) != 1 || !seen[".github/workflows/caller.yaml"] {
		t.Fatalf("unrelated valid YAML blocked caller discovery: %v, %v", seen, err)
	}
}

func TestWorkflowDiscoveryReadsEveryDocument(t *testing.T) {
	for _, test := range []struct {
		name, data      string
		caller, invalid bool
	}{
		{"no caller", "env: &shared {EXAMPLE: safe}\njobs: {first: {env: *shared}}\n", false, false},
		{"later caller", "name: harmless\n---\nenv: {KSAIL_VERSION: '7.195.0'}\n", true, false},
		{"text is not a key", "name: KSAIL_VERSION\n", false, false},
		{"malformed unrelated suffix", "name: harmless\n---\n[", false, true},
		{"malformed caller suffix", "env: {KSAIL_VERSION: '7.195.0'}\n---\n[", false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			caller, err := hasWorkflowPin([]byte(test.data))
			if (err != nil) != test.invalid || caller != test.caller {
				t.Fatalf("caller = %t, error = %v", caller, err)
			}
		})
	}
}

func TestPinCallerStillRejectsAliases(t *testing.T) {
	data := []byte("env: &shared {KSAIL_VERSION: '7.195.0'}\njobs: {first: {env: *shared}}\n")
	caller, err := hasWorkflowPin(data)
	if err != nil || !caller {
		t.Fatalf("pin caller not discovered: %v", err)
	}
	if _, err := verifyPins(data); err == nil || !strings.Contains(err.Error(), "aliases are unsupported") {
		t.Fatalf("real pin caller ambiguity passed: %v", err)
	}
}

func TestCurrentWorkflowPinInventoryIsComplete(t *testing.T) {
	root := filepath.Join("..", "..")
	seen, err := discoverWorkflowPins(root)
	if err != nil {
		t.Fatal(err)
	}
	// This non-Talos, disposable Cilium proof has a separately audited CLI /
	// image pairing. It is accounted for, not adopted by the deployment fold.
	const ciliumProof = ".github/workflows/prove-cilium-default-deny.yaml"
	data, err := os.ReadFile(filepath.Join(root, ciliumProof))
	if err != nil {
		t.Fatal(err)
	}
	version, err := verifyPins(data)
	if err != nil || version != "7.193.8" || !seen[ciliumProof] {
		t.Fatalf("independent Cilium proof profile changed: %s, %v", version, err)
	}
	delete(seen, ciliumProof)
	// Account for Testkube suites that create a disposable cluster with KSail
	// outside the operational Talos fold. The WebApp fixture creates Kind directly.
	const testkubeRunner = ".github/workflows/testkube.yaml"
	data, err = os.ReadFile(filepath.Join(root, testkubeRunner))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "ksail project init ") {
		if _, err := verifyPins(data); err != nil || !seen[testkubeRunner] {
			t.Fatalf("isolated Testkube runner profile is unqualified: %v", err)
		}
		delete(seen, testkubeRunner)
	}
	data, err = os.ReadFile(filepath.Join(root, storagePoolPreviewWorkflow))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verifyPins(data); err != nil || !seen[storagePoolPreviewWorkflow] {
		t.Fatalf("read-only storage preview profile is unqualified: %v", err)
	}
	delete(seen, storagePoolPreviewWorkflow)
	if len(seen) != len(workflowPinFixtures) {
		t.Fatalf("actual caller inventory differs from exercised fixtures: %v", seen)
	}
	for _, path := range workflowPinFixtures {
		if !seen[path] {
			t.Fatalf("unexercised or missing operational workflow %s", path)
		}
	}
}
func pin(version string) []byte {
	return []byte("env:\n  KSAIL_VERSION: '" + version + "'\n")
}

func TestWorkloadValidationUsesAnIndependentReleasePin(t *testing.T) {
	workflow := []byte("env:\n  KSAIL_VERSION: '7.216.59'\n  KSAIL_WORKLOAD_VALIDATION_VERSION: '7.218.0'\n")
	if version, err := verifyPins(workflow); err != nil || version != "7.216.59" {
		t.Fatalf("deployment version = %q, error = %v", version, err)
	}
	if version, err := verifyVersionPins(workloadValidationPin, workflow); err != nil || version != "7.218.0" {
		t.Fatalf("workload validation version = %q, error = %v", version, err)
	}
	if _, err := verifyVersionPins(workloadValidationPin, pin("7.216.59")); err == nil {
		t.Fatal("deployment pin passed as the workload validation pin")
	}
}

func TestPinsMustBeUniformExplicitReleaseVersions(t *testing.T) {
	ci := "jobs:\n  deploy-prod:\n    steps:\n      - env:\n          KSAIL_VERSION: '7.193.6'\n      - env:\n          KSAIL_VERSION: '7.193.6'\n"
	cd := "jobs:\n  deploy:\n    steps:\n      - env:\n          KSAIL_VERSION: '7.193.6'\n"
	if version, err := verifyPins([]byte(ci), []byte(cd)); err != nil || version != "7.193.6" {
		t.Fatalf("uniform pins: version %q, error %v", version, err)
	}
	for _, test := range []struct {
		name    string
		pins    [][]byte
		wantErr string
	}{
		{"no evidence", nil, "deployment pin evidence absent"},
		{"one pin of several differs", [][]byte{[]byte(strings.Replace(ci, "7.193.6", "7.193.8", 1)), []byte(cd)}, "divergent KSail deployment pins"},
		{"mixed CI pin", [][]byte{pin("7.194.10"), pin("7.195.0"), pin("7.195.0")}, "divergent KSail deployment pins"},
		{"mixed CD pin", [][]byte{pin("7.195.0"), pin("7.194.10"), pin("7.195.0")}, "divergent KSail deployment pins"},
		{"mixed action pin", [][]byte{pin("7.195.0"), pin("7.195.0"), pin("7.194.10")}, "divergent KSail deployment pins"},
		{"missing pin", [][]byte{[]byte("jobs: {}\n"), []byte(cd)}, "missing explicit KSAIL_VERSION"},
		{"malformed document", [][]byte{[]byte("jobs: ["), []byte(cd)}, "invalid deployment pin document"},
		{"unquoted number", [][]byte{[]byte("env:\n  KSAIL_VERSION: 7.195\n")}, "not an explicit release version"},
		{"floating version", [][]byte{pin("latest")}, "not an explicit release version"},
		{"prefixed version", [][]byte{pin("v7.195.0")}, "not an explicit release version"},
		{"version with a ref suffix", [][]byte{pin("7.195.0^{}")}, "not an explicit release version"},
		{"version with a path", [][]byte{pin("7.195.0/../../heads/main")}, "not an explicit release version"},
		{"version with a trailing newline", [][]byte{[]byte("env:\n  KSAIL_VERSION: \"7.195.0\\n\"\n")}, "not an explicit release version"},
		{"empty version", [][]byte{pin("")}, "not an explicit release version"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if version, err := verifyPins(test.pins...); err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("verifyPins = %q, %v; want error containing %q", version, err, test.wantErr)
			}
		})
	}
}
