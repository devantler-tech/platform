package main

import (
	"strings"
	"testing"
)

func TestResolveRoleStore(t *testing.T) {
	const (
		engineerID = "agents/agentic-engineer-claude-subscription"
		improverID = "agents/agent-improver-claude-subscription"
		engineer   = "http://engineer-store:8080"
		improver   = "http://improver-store:8080"
		config     = `[
			{"agent":"` + engineerID + `","role":"agentic-engineer","origin":"` + engineer + `"},
			{"agent":"` + improverID + `","role":"agent-improver","origin":"` + improver + `"}
		]`
		identity = "gen_ai.main_agent.id="
	)
	for _, test := range []struct {
		name        string
		attributes  string
		bindings    string
		wantRole    string
		wantAddress string
	}{
		{"engineer", "service.version=one," + identity + engineerID, config, "agentic-engineer", engineer},
		{"improver", identity + strings.Replace(improverID, "/", "%2F", 1), config, "agent-improver", improver},
		{"other namespace", identity + strings.Replace(engineerID, "agents/", "other/", 1), config, "", ""},
		{"alias only", "gen_ai.main_agent.name=agent-improver-claude-subscription", config, "", ""},
		{"two identity values", identity + engineerID + "," + identity + improverID, config, "", ""},
		{"invalid encoding", identity + "%zz", config, "", ""},
		{"empty bindings", identity + engineerID, "", "", ""},
		{"shared store", identity + engineerID, strings.Replace(config, improver, engineer+"/", 1), "", ""},
		{"shared role", identity + engineerID, strings.Replace(config, `"role":"agent-improver"`, `"role":"agentic-engineer"`, 1), "", ""},
		{"shared agent", identity + engineerID, strings.Replace(config, improverID, engineerID, 1), "", ""},
		{"store contains a path", identity + engineerID, strings.Replace(config, engineer, engineer+"/memory", 1), "", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := resolveRoleStore(test.attributes, test.bindings)
			if test.wantRole == "" {
				if err == nil {
					t.Fatal("expected binding to be rejected")
				}
				return
			}
			if err != nil || got.Role != test.wantRole || got.Origin != test.wantAddress {
				t.Fatalf("got %+v (%v), want role %q and origin %q", got, err, test.wantRole, test.wantAddress)
			}
		})
	}
}
