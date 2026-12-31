package workspace_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/devantler-tech/platform/scripts/kagent-harness/workspace"
)

const (
	resourceAttributes = "OTEL_RESOURCE_ATTRIBUTES="
	agentAttribute     = "gen_ai.main_agent.id="
	closedLow          = "agentic-engineer%2Fkturbine-claude-closed-low"
	closedMedium       = "agentic-engineer%2Fkturbine-claude-closed-medium"
	lowEnvironment     = resourceAttributes + agentAttribute + closedLow
)

func TestForComparison(t *testing.T) {
	for _, test := range []struct {
		name        string
		environment []string
		want        bool
	}{
		{name: "closed low", environment: []string{"PATH=/bin", lowEnvironment}, want: true},
		{name: "closed medium", environment: []string{resourceAttributes + "service.name=claude, " + agentAttribute + closedMedium + ",other=ok"}, want: true},
		{name: "literal slash", environment: []string{resourceAttributes + agentAttribute + "agentic-engineer/kturbine-claude-closed-medium"}, want: true},
		{name: "missing environment"},
		{name: "missing attribute", environment: []string{resourceAttributes + "service.name=" + closedLow}},
		{name: "different environment key", environment: []string{"OTHER_" + lowEnvironment}},
		{name: "different attribute key", environment: []string{resourceAttributes + "other." + agentAttribute + closedLow}},
		{name: "different namespace", environment: []string{resourceAttributes + agentAttribute + "other/kturbine-claude-closed-low"}},
		{name: "public comparison", environment: []string{resourceAttributes + agentAttribute + "agentic-engineer/kturbine-claude-low"}},
		{name: "engineer", environment: []string{resourceAttributes + agentAttribute + "agentic-engineer/agentic-engineer-claude-subscription"}},
		{name: "identity suffix", environment: []string{lowEnvironment + "-extra"}},
		{name: "bad encoding", environment: []string{resourceAttributes + agentAttribute + "agentic-engineer%XXkturbine-claude-closed-low"}},
		{name: "empty attribute", environment: []string{resourceAttributes + agentAttribute}},
		{name: "duplicate attribute", environment: []string{lowEnvironment + "," + agentAttribute + closedLow}},
		{name: "conflicting attributes", environment: []string{lowEnvironment + "," + agentAttribute + closedMedium}},
		{name: "duplicate environment", environment: []string{lowEnvironment, resourceAttributes + "service.name=claude"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := workspace.ForComparison(test.environment); got != test.want {
				t.Fatalf("ForComparison(%q) = %t, want %t", test.environment, got, test.want)
			}
		})
	}
}

func TestPrepareScopesGoDirectories(t *testing.T) {
	parent := t.TempDir()
	passthrough := []string{lowEnvironment, "HOME=/home/claude", "GOCACHEPROG=preserve=equals"}
	inherited := append(slices.Clone(passthrough), "GOPATH=/first/go", "GOCACHE=/old/cache", "TMPDIR=/old/tmp", "GOPATH=/last/go")
	original := slices.Clone(inherited)
	prepared, err := workspace.Prepare(parent, inherited)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(inherited, original) {
		t.Fatalf("Prepare modified its input: %q, want %q", inherited, original)
	}

	keys := []string{"GOPATH", "GOCACHE", "TMPDIR"}
	paths := make(map[string]string, len(keys))
	var preserved []string
	for _, entry := range prepared {
		key, value, _ := strings.Cut(entry, "=")
		if !slices.Contains(keys, key) {
			preserved = append(preserved, entry)
			continue
		}
		if previous, exists := paths[key]; exists {
			t.Fatalf("%s has multiple values: %q and %q", key, previous, value)
		}
		paths[key] = value
	}
	slices.Sort(preserved)
	slices.Sort(passthrough)
	if !slices.Equal(preserved, passthrough) {
		t.Errorf("unrelated environment = %q, want %q", preserved, passthrough)
	}
	taskDir, err := filepath.EvalSymlinks(filepath.Join(parent, "task"))
	if err != nil {
		t.Fatal(err)
	}
	used := make(map[string]string, len(keys))
	for _, key := range keys {
		path, err := filepath.EvalSymlinks(paths[key])
		if err != nil {
			t.Fatalf("%s directory %q: %v", key, paths[key], err)
		}
		relative, err := filepath.Rel(taskDir, path)
		if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			t.Fatalf("%s directory %q is outside %q", key, path, taskDir)
		}
		if other, exists := used[path]; exists {
			t.Fatalf("%s and %s share %q", key, other, path)
		}
		used[path] = key
		writeFixture(t, filepath.Join(path, ".resume"), key)
	}
	if _, err := workspace.Prepare(parent, inherited); err != nil {
		t.Fatalf("preparing a resumed task: %v", err)
	}
	for path, key := range used {
		checkFixture(t, filepath.Join(path, ".resume"), key)
	}
}

func TestCleanRemovesReadOnlyTaskTree(t *testing.T) {
	parent := t.TempDir()
	taskDir := filepath.Join(parent, "task")
	moduleDir := filepath.Join(taskDir, ".go", "pkg", "mod", "example.test", "repo@v1.0.0")
	sourceDir := filepath.Join(moduleDir, "subpkg")
	if err := os.MkdirAll(sourceDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(sourceDir, "fixture.go"), "package subpkg")
	writeFixture(t, filepath.Join(taskDir, ".scratch"), "discard")

	for _, name := range []string{"result.json", "checks.json", ".report.md"} {
		writeFixture(t, filepath.Join(parent, name), name)
	}
	protected := t.TempDir()
	protectedFile := filepath.Join(protected, "sentinel")
	writeFixture(t, protectedFile, "keep")
	makeReadOnly(t, protected)
	if err := os.Symlink(protected, filepath.Join(moduleDir, ".linked-module")); err != nil {
		t.Fatal(err)
	}
	makeReadOnly(t, moduleDir)
	makeReadOnly(t, sourceDir)

	for range 2 {
		if err := workspace.Clean(parent); err != nil {
			t.Fatalf("Clean: %v", err)
		}
		checkMissing(t, taskDir)
	}
	for _, name := range []string{"result.json", "checks.json", ".report.md"} {
		checkFixture(t, filepath.Join(parent, name), name)
	}
	checkFixture(t, protectedFile, "keep")
	info, err := os.Stat(protected)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o555 {
		t.Errorf("linked directory mode = %o, want 555", info.Mode().Perm())
	}

	missing := filepath.Join(parent, "missing-parent")
	if err := workspace.Clean(missing); err != nil {
		t.Fatalf("cleaning a missing parent: %v", err)
	}
	checkMissing(t, missing)
}

func TestTaskRootSymlink(t *testing.T) {
	parent := t.TempDir()
	protected := filepath.Join(parent, "other-task")
	if err := os.Mkdir(protected, 0o700); err != nil {
		t.Fatal(err)
	}
	protectedFile := filepath.Join(protected, "sentinel")
	writeFixture(t, protectedFile, "keep")
	taskDir := filepath.Join(parent, "task")
	if err := os.Symlink("other-task", taskDir); err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.Prepare(parent, []string{lowEnvironment}); err == nil {
		t.Error("Prepare accepted a symlink at the task root")
	}
	entries, err := os.ReadDir(protected)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "sentinel" {
		t.Errorf("Prepare touched the symlink target: %v", entries)
	}
	if err := workspace.Clean(parent); err != nil {
		t.Fatalf("cleaning a symlink at the task root: %v", err)
	}
	checkMissing(t, taskDir)
	checkFixture(t, protectedFile, "keep")
}

func TestPrepareRejectsCacheSymlink(t *testing.T) {
	parent := t.TempDir()
	inherited := []string{lowEnvironment}
	prepared, err := workspace.Prepare(parent, inherited)
	if err != nil {
		t.Fatal(err)
	}
	var cache string
	for _, entry := range prepared {
		if value, ok := strings.CutPrefix(entry, "GOCACHE="); ok {
			cache = value
			break
		}
	}
	if cache == "" {
		t.Fatal("Prepare omitted GOCACHE")
	}

	protected := filepath.Join(parent, "task", "other-cache")
	if err := os.Mkdir(protected, 0o700); err != nil {
		t.Fatal(err)
	}
	protectedFile := filepath.Join(protected, "sentinel")
	writeFixture(t, protectedFile, "keep")
	if err := os.Remove(cache); err != nil {
		t.Fatal(err)
	}
	target, err := filepath.Rel(filepath.Dir(cache), protected)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, cache); err != nil {
		t.Fatal(err)
	}

	if _, err := workspace.Prepare(parent, inherited); err == nil {
		t.Error("Prepare accepted a symlink at the Go build cache")
	}
	checkFixture(t, protectedFile, "keep")
}

func writeFixture(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

func checkFixture(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != want {
		t.Errorf("reading %q: got %q and %v, want %q", path, got, err, want)
	}
}

func checkMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Lstat(%q) error = %v, want file missing", path, err)
	}
}

func makeReadOnly(t *testing.T, path string) {
	t.Helper()
	if err := os.Chmod(path, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(path, 0o700); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Error(err)
		}
	})
}
