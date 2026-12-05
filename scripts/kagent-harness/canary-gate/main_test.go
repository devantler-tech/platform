package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReadConfigPinsPrivateControllerAndIdentity(t *testing.T) {
	first := time.Date(2026, 12, 5, 11, 7, 0, 0, time.UTC)
	base := serviceConfig{
		Controller: "canary-controller.example.svc.cluster.local:8443", ControllerTrust: "/trust/ca.pem",
		ControllerIdentity: "/identity/client.pem", SchedulerToken: "/identity/scheduler.jwt",
		AgentUID: fixtureExecutionID, RuntimeRevision: strings.Repeat("a", 64),
		ScheduleID: "019a4620-b570-4f70-8ca9-c4f3e51a0ce2", ScheduleOwner: "fixture-owner",
		First: first, Second: first.Add(12 * time.Minute), ReceiptDirectory: "/data",
		TLSCert: "/identity/tls.crt", TLSKey: "/identity/tls.key",
	}
	for _, test := range []struct {
		name   string
		change func(*serviceConfig)
		suffix string
		ok     bool
	}{
		{name: "bound fixture", ok: true},
		{name: "external controller", change: func(c *serviceConfig) { c.Controller = "example.invalid:8443" }},
		{name: "relative credential", change: func(c *serviceConfig) { c.SchedulerToken = "token" }},
		{name: "fake revision", change: func(c *serviceConfig) { c.RuntimeRevision = strings.Repeat("z", 64) }},
		{name: "second record", suffix: "{}"},
		{name: "oversized record", suffix: strings.Repeat(" ", 16<<10)},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := base
			if test.change != nil {
				test.change(&cfg)
			}
			body, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "gate.json")
			if err := os.WriteFile(path, append(body, test.suffix...), 0600); err != nil {
				t.Fatal(err)
			}
			got, err := readConfig(path)
			if (err == nil) != test.ok {
				t.Fatalf("readConfig accepted=%t, want %t", err == nil, test.ok)
			}
			if test.ok && (got.ScheduleID != cfg.ScheduleID || !got.Second.Equal(cfg.Second)) {
				t.Fatal("the configuration lost the approved schedule binding")
			}
		})
	}
}
