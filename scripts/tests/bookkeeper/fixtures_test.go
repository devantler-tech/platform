package bookkeeper_test

import (
	"bytes"
	"errors"
	"io"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"gopkg.in/yaml.v3"
)

func root() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Clean(filepath.Join(filepath.Dir(file), "../../.."))
}

func render(t *testing.T, paths ...string) []map[string]any {
	t.Helper()
	path := "k8s/providers/hetzner/apps"
	if len(paths) > 0 {
		path = paths[0]
	}
	out, err := exec.Command("kubectl", "kustomize", filepath.Join(root(), path)).CombinedOutput()
	if err != nil {
		t.Fatalf("render production apps: %v: %s", err, out)
	}
	decoder := yaml.NewDecoder(bytes.NewReader(out))
	var objects []map[string]any
	for {
		var object map[string]any
		if err := decoder.Decode(&object); errors.Is(err, io.EOF) {
			return objects
		} else if err != nil {
			t.Fatal(err)
		}
		if object != nil {
			objects = append(objects, object)
		}
	}
}

func field(t *testing.T, object map[string]any, keys ...string) any {
	t.Helper()
	var current any = object
	for _, key := range keys {
		mapping, ok := current.(map[string]any)
		if !ok {
			t.Fatalf("%v: expected mapping at %s, got %T", keys, key, current)
		}
		current = mapping[key]
	}
	return current
}

func object(t *testing.T, objects []map[string]any, kind, namespace, name string) map[string]any {
	t.Helper()
	for _, item := range objects {
		metadata, _ := item["metadata"].(map[string]any)
		if item["kind"] == kind && metadata["namespace"] == namespace && metadata["name"] == name {
			return item
		}
	}
	t.Fatalf("missing %s %s/%s in production render", kind, namespace, name)
	return nil
}
