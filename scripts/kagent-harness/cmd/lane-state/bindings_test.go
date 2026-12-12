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

// One Codex harness serves the OpenAI API and the ChatGPT plan: both
// providers' Agents of a role share the role's store, and only the plan's
// Agents name the sign-in store.
func TestResolveRoleStoreWithSignIn(t *testing.T) {
	const (
		engineer = "http://agentic-engineer-lane-store:8080"
		improver = "http://agent-improver-lane-store:8080"
		signIn   = "http://openai-sign-in:8080"
		identity = "gen_ai.main_agent.id=agents/"
		config   = `[
			{"agent":"agents/agentic-engineer-openai-api","role":"agentic-engineer","origin":"` + engineer + `"},
			{"agent":"agents/agent-improver-openai-api","role":"agent-improver","origin":"` + improver + `"},
			{"agent":"agents/agentic-engineer-openai-subscription","role":"agentic-engineer","origin":"` + engineer + `","signIn":"` + signIn + `"},
			{"agent":"agents/agent-improver-openai-subscription","role":"agent-improver","origin":"` + improver + `","signIn":"` + signIn + `"}
		]`
	)
	for _, test := range []struct {
		agent, want string
	}{
		{"agentic-engineer-openai-api", "agentic-engineer " + engineer},
		{"agent-improver-openai-api", "agent-improver " + improver},
		{"agentic-engineer-openai-subscription", "agentic-engineer " + engineer + " " + signIn},
		{"agent-improver-openai-subscription", "agent-improver " + improver + " " + signIn},
	} {
		got, err := resolveRoleStore(identity+test.agent, config)
		if err != nil || resolvedBinding(got) != test.want {
			t.Errorf("%s: got %q (%v), want %q", test.agent, resolvedBinding(got), err, test.want)
		}
	}

	fifth := strings.Replace(config, "\n\t\t]", `,
			{"agent":"agents/agentic-engineer-other","role":"agentic-engineer","origin":"`+engineer+`"}
		]`, 1)
	for _, test := range []struct {
		name, bindings string
	}{
		{"sign-in is a role's store", strings.ReplaceAll(config, `"signIn":"`+signIn, `"signIn":"`+engineer+"/")},
		{"sign-in without a port", strings.ReplaceAll(config, signIn, "http://openai-sign-in")},
		{"sign-in with a path", strings.ReplaceAll(config, signIn, signIn+"/sign-in/")},
		{"sign-in over HTTPS", strings.ReplaceAll(config, signIn, "https://openai-sign-in:8443")},
		{"misspelt sign-in", strings.ReplaceAll(config, `"signIn"`, `"sign_in"`)},
		{"a role with two stores", strings.Replace(config, `"role":"agentic-engineer","origin":"`+engineer+`","signIn"`,
			`"role":"agentic-engineer","origin":"http://other-store:8080","signIn"`, 1)},
		{"two roles in one store", strings.Replace(config, `"role":"agent-improver","origin":"`+improver+`","signIn"`,
			`"role":"agent-improver","origin":"`+engineer+`","signIn"`, 1)},
		{"more than two providers", fifth},
		{"trailing data", config + "[]"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got, err := resolveRoleStore(identity+"agentic-engineer-openai-subscription", test.bindings); err == nil {
				t.Fatalf("got %+v, want the bindings rejected", got)
			}
		})
	}
}
