// Package workspace owns the disposable files of a closed comparison turn.
package workspace

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const task = "task"

// ForComparison reads the Agent identity compiled into the child environment.
// Only the two closed comparison Agents use the disposable workspace.
func ForComparison(environment []string) bool {
	const attributesKey = "OTEL_RESOURCE_ATTRIBUTES="
	var attributes string
	found := false
	for _, entry := range environment {
		if value, ok := strings.CutPrefix(entry, attributesKey); ok {
			if found {
				return false
			}
			attributes, found = value, true
		}
	}
	var agent string
	for field := range strings.SplitSeq(attributes, ",") {
		key, value, _ := strings.Cut(strings.TrimSpace(field), "=")
		if key != "gen_ai.main_agent.id" {
			continue
		}
		decoded, err := url.PathUnescape(value)
		if err != nil || decoded == "" || agent != "" {
			return false
		}
		agent = decoded
	}
	return agent == "agentic-engineer/kturbine-claude-closed-low" ||
		agent == "agentic-engineer/kturbine-claude-closed-medium"
}

// Prepare keeps the Go caches and temporary builds under the comparison's task
// directory. The caller retains the provider's transcript in the session.
func Prepare(parent string, environment []string) ([]string, error) {
	root, err := os.OpenRoot(parent)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	if err := mkdir(root, task); err != nil {
		return nil, err
	}
	tree, err := openTask(root)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tree.Close() }()
	environment = slices.Clone(environment)
	for _, dir := range []struct{ key, name string }{
		{"GOPATH", ".go"}, {"GOCACHE", ".go-build"}, {"TMPDIR", ".tmp"},
	} {
		if err := mkdir(tree, dir.name); err != nil {
			return nil, err
		}
		prefix := dir.key + "="
		environment = slices.DeleteFunc(environment, func(entry string) bool { return strings.HasPrefix(entry, prefix) })
		environment = append(environment, prefix+filepath.Join(parent, task, dir.name))
	}
	return environment, nil
}

func mkdir(root *os.Root, name string) error {
	if err := root.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	info, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%q is not a workspace directory", name)
	}
	return nil
}

func openTask(root *os.Root) (*os.Root, error) {
	info, err := root.Lstat(task)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%q is not a workspace directory", task)
	}
	tree, err := root.OpenRoot(task)
	if err != nil {
		return nil, err
	}
	opened, err := tree.Stat(".")
	if err == nil && os.SameFile(info, opened) {
		return tree, nil
	}
	_ = tree.Close()
	return nil, fmt.Errorf("%q changed while opening the workspace", task)
}

// Clean removes the task tree after the driver has stopped its process group.
// A missing tree is already clean. A replacement link is unlinked in place.
func Clean(parent string) error {
	root, err := os.OpenRoot(parent)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := root.RemoveAll(task); !errors.Is(err, fs.ErrPermission) {
		return err
	}

	tree, err := openTask(root)
	if err != nil {
		return err
	}
	defer func() { _ = tree.Close() }()
	// Go's downloaded modules contain directories without owner write
	// access. Change only directories still present inside the task root.
	if err := fs.WalkDir(tree.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.IsDir() {
			return err
		}
		info, err := entry.Info()
		if err != nil || info.Mode().Perm()&0o700 == 0o700 {
			return err
		}
		return tree.Chmod(path, info.Mode().Perm()|0o700)
	}); err != nil {
		return err
	}
	return root.RemoveAll(task)
}
