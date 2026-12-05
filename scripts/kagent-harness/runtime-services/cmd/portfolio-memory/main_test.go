package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devantler-tech/platform/kagent-runtime-services/internal/actorauth"
)

func TestSharedMemoryCreatesAndReopensPrivateDirectory(t *testing.T) {
	volume := t.TempDir()
	if err := os.Chmod(volume, 0o775); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(volume, "notes")
	first, err := openMemoryDirectory(path)
	if err != nil {
		t.Fatal(err)
	}
	want := memoryReceipt{Key: "rollout-handoff", Summary: "Keep the original note"}
	_, writeErr := writeMemory(first, want)
	if closeErr := first.Close(); closeErr != nil || writeErr != nil {
		t.Fatalf("write = %v, close = %v", writeErr, closeErr)
	}
	reopened, err := openMemoryDirectory(path)
	if err != nil {
		t.Fatal(err)
	}
	got, readErr := readMemory(reopened, want.Key)
	if closeErr := reopened.Close(); closeErr != nil || readErr != nil || got != want {
		t.Fatalf("reopened note = %+v, read = %v, close = %v", got, readErr, closeErr)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("memory directory is not owner-only: %v, %v", info, err)
	}
}

func TestSharedMemoryRejectsBroadDirectoryAndSymlink(t *testing.T) {
	volume := t.TempDir()
	broad := filepath.Join(volume, "broad")
	if err := os.Mkdir(broad, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(broad, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(volume, "private"), 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(volume, "alias")
	if err := os.Symlink("private", alias); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{broad, alias} {
		root, err := openMemoryDirectory(path)
		if err == nil {
			if err := root.Close(); err != nil {
				t.Error(err)
			}
			t.Errorf("unexpectedly admitted %s", filepath.Base(path))
		}
	}
}

func TestSharedMemoryRequiresExplicitProductionIdentities(t *testing.T) {
	binding := actorauth.Binding{
		Namespace: "agentic-engineer", Agent: "agent-improver-claude-api",
		UID: "2a3a1600-a009-4000-8010-110000000001", Revision: strings.Repeat("a", 64),
	}
	valid := func() serviceConfig {
		return serviceConfig{
			Controller:      "portfolio-memory-controller-proxy.agentic-engineer.svc.cluster.local:18443",
			ControllerTrust: "/trust/ca.pem", ControllerIdentity: "/trust/client.pem",
			MemoryDirectory: "/data/memory", TLSCert: "/tls/tls.crt", TLSKey: "/tls/tls.key",
			Agents: []actorauth.Binding{binding},
		}
	}
	for _, test := range []struct {
		name   string
		change func(*serviceConfig)
		reject bool
	}{
		{name: "private Service and exact binding"},
		{name: "public identity endpoint", reject: true, change: func(c *serviceConfig) { c.Controller = "example.invalid:443" }},
		{name: "empty bindings", reject: true, change: func(c *serviceConfig) { c.Agents = nil }},
		{name: "duplicate binding", reject: true, change: func(c *serviceConfig) { c.Agents = append(c.Agents, binding) }},
		{name: "missing UID", reject: true, change: func(c *serviceConfig) { c.Agents[0].UID = "" }},
		{name: "unpinned revision", reject: true, change: func(c *serviceConfig) { c.Agents[0].Revision = "latest" }},
		{name: "relative store", reject: true, change: func(c *serviceConfig) { c.MemoryDirectory = "data" }},
		{name: "two reviewed revisions of the same Agent", change: func(c *serviceConfig) {
			updated := binding
			updated.Revision = strings.Repeat("b", 64)
			c.Agents = append(c.Agents, updated)
		}},
		{name: "old and replacement Agent both retained", reject: true, change: func(c *serviceConfig) {
			replacement := binding
			replacement.UID = "2a3a1600-a009-4000-8010-110000000002"
			replacement.Revision = strings.Repeat("b", 64)
			c.Agents = append(c.Agents, replacement)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := valid()
			if test.change != nil {
				test.change(&cfg)
			}
			data, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			_, err = readConfig(path)
			if (err != nil) != test.reject {
				t.Fatalf("readConfig returned %v", err)
			}
		})
	}
}
