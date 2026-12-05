package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devantler-tech/platform/kagent-runtime-services/internal/actorauth"
)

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
	}{
		{name: "private Service and exact binding"},
		{name: "public identity endpoint", change: func(c *serviceConfig) { c.Controller = "example.invalid:443" }},
		{name: "empty bindings", change: func(c *serviceConfig) { c.Agents = nil }},
		{name: "duplicate binding", change: func(c *serviceConfig) { c.Agents = append(c.Agents, binding) }},
		{name: "missing UID", change: func(c *serviceConfig) { c.Agents[0].UID = "" }},
		{name: "unpinned revision", change: func(c *serviceConfig) { c.Agents[0].Revision = "latest" }},
		{name: "relative store", change: func(c *serviceConfig) { c.MemoryDirectory = "data" }},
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
			if (err != nil) != (test.change != nil) {
				t.Fatalf("readConfig returned %v", err)
			}
		})
	}
}
