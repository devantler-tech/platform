package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
)

func TestObserveIdentity(t *testing.T) {
	fixture := newFixture()
	got, err := observe(t.Context(), fixture.read)
	if err != nil {
		t.Fatal(err)
	}
	if got.Revision != fixture.revision || len(got.Agents) != 1 || got.Agents[0].Agent != "agentic-engineer" ||
		got.Agents[0].UID != "11111111-2222-4333-8444-555555555555" || got.Agents[0].Revision != strings.Repeat("c", 64) {
		t.Fatalf("readback did not bind the exact deployed Agent: %+v", got)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "private input") || strings.Contains(string(raw), "private error") {
		t.Fatal("readback retained fields outside the Agent identity")
	}
	if fixture.sourceCalls != 2 || fixture.ownerCalls != 2 {
		t.Fatal("the readback did not verify Flux on both sides of the Agent read")
	}
}

func TestRefuseUnboundIdentity(t *testing.T) {
	cases := map[string]func(*fixture){
		"read denied": func(f *fixture) { f.agents = "" },
		"missing agents": func(f *fixture) {
			f.agents = `{"apiVersion":"api.kagent.dev/v1alpha3","kind":"AgentList","items":[]}`
		},
		"paginated list": func(f *fixture) {
			f.agents = strings.Replace(f.agents, `"items":`, `"metadata":{"continue":"next"},"items":`, 1)
		},
		"missing owned agent": func(f *fixture) {
			f.inventory += `,{"id":"agentic-engineer_agent-improver-claude_api.kagent.dev_Agent","v":"v1alpha3"}`
		},
		"unknown live agent": func(f *fixture) {
			f.inventory = strings.ReplaceAll(f.inventory, "agentic-engineer_agentic-engineer_", "agentic-engineer_other-agent_")
		},
		"owner inventory drift": func(f *fixture) {
			f.nextInventory = `{"id":"agentic-engineer_renamed-agent_api.kagent.dev_Agent","v":"v1alpha3"}`
		},
		"unmanaged identity": func(f *fixture) {
			f.agents = strings.Replace(f.agents, `"kustomize.toolkit.fluxcd.io/name":"infrastructure"`,
				`"kustomize.toolkit.fluxcd.io/name":"apps"`, 1)
		},
		"retired revision": func(f *fixture) {
			f.agents = strings.Replace(f.agents, strings.Repeat("c", 64), strings.Repeat("d", 64), 1)
		},
		"stale ready status": func(f *fixture) {
			f.agents = strings.Replace(f.agents, `"observedGeneration":4`, `"observedGeneration":3`, 1)
		},
		"failed compilation": func(f *fixture) {
			f.agents = strings.Replace(f.agents, `"status":"True"`, `"status":"False"`, 1)
		},
		"unverified source": func(f *fixture) { f.verified = "False" },
		"source drift": func(f *fixture) {
			f.nextRevision = "latest@sha256:" + strings.Repeat("b", 64)
		},
		"successful source but stale owner": func(f *fixture) { f.applied = "latest@sha256:" + strings.Repeat("b", 64) },
		"reconcile in progress":             func(f *fixture) { f.attempted = "latest@sha256:" + strings.Repeat("b", 64) },
	}
	for name, modify := range cases {
		t.Run(name, func(t *testing.T) {
			data := newFixture()
			modify(data)
			if got, err := observe(t.Context(), data.read); err == nil || len(got.Agents) != 0 {
				t.Fatalf("invalid input produced identity evidence: %+v %v", got, err)
			}
		})
	}
}

func TestRefuseOtherDispatchEnvironments(t *testing.T) {
	binding := map[string]string{
		"GITHUB_REPOSITORY":  "devantler-tech/platform",
		"GITHUB_EVENT_NAME":  "workflow_dispatch",
		"GITHUB_REF":         "refs/heads/main",
		"GITHUB_RUN_ATTEMPT": "1",
		"PROD_OPERATION":     "observe-kagent-identities",
		"GITHUB_SHA":         strings.Repeat("a", 40),
	}
	get := func(key string) string { return binding[key] }
	if !allowedEnvironment(get) {
		t.Fatal("reviewed dispatch environment was rejected")
	}
	for key, value := range binding {
		t.Run(key, func(t *testing.T) {
			delete(binding, key)
			defer func() { binding[key] = value }()
			if allowedEnvironment(get) {
				t.Fatal("accepted a dispatch without the expected identity field")
			}
		})
	}
}

func TestBoundKubernetesOutput(t *testing.T) {
	stream := struct{ io.Reader }{strings.NewReader(strings.Repeat("x", (2<<20)+1))}
	var output boundedOutput
	if _, err := io.Copy(&output, stream); err == nil {
		t.Fatal("accepted oversized Kubernetes output")
	}
}

type fixture struct {
	revision, applied, attempted, nextRevision, verified, agents string
	inventory, nextInventory                                     string
	sourceCalls, ownerCalls                                      int
}

func newFixture() *fixture {
	revision := "latest@sha256:" + strings.Repeat("a", 64)
	return &fixture{revision: revision, applied: revision, attempted: revision, nextRevision: revision, verified: "True",
		inventory: `{"id":"agentic-engineer_agentic-engineer_api.kagent.dev_Agent","v":"v1alpha3"}`, agents: fmt.Sprintf(
			`{"apiVersion":"api.kagent.dev/v1alpha3","kind":"AgentList","items":[{
			"metadata":{"name":"agentic-engineer","namespace":"agentic-engineer","uid":"11111111-2222-4333-8444-555555555555","generation":4,"labels":{
				"kustomize.toolkit.fluxcd.io/name":"infrastructure","kustomize.toolkit.fluxcd.io/namespace":"flux-system"}},
			"spec":{"prompt":"private input"},
			"status":{"observedGeneration":4,"desiredRevision":%q,"latestSuccessfulRevision":%q,
				"conditions":[{"type":"Ready","status":"True","observedGeneration":4,"message":"private error"}]}}]}`,
			strings.Repeat("c", 64), strings.Repeat("c", 64))}
}

func (f *fixture) read(_ context.Context, path string) ([]byte, error) {
	switch path {
	case sourcePath:
		f.sourceCalls++
		revision := f.revision
		if f.sourceCalls > 1 {
			revision = f.nextRevision
		}
		return fmt.Appendf(nil, `{"metadata":{"generation":8},"status":{"observedGeneration":8,"artifact":{"revision":%q},"conditions":[
			{"type":"Ready","status":"True","observedGeneration":8},{"type":"SourceVerified","status":%q,"observedGeneration":8}]}}`, revision, f.verified), nil
	case ownerPath:
		f.ownerCalls++
		inventory := f.inventory
		if f.ownerCalls > 1 && f.nextInventory != "" {
			inventory = f.nextInventory
		}
		return fmt.Appendf(nil, `{"metadata":{"generation":3},"status":{"observedGeneration":3,"lastAppliedRevision":%q,"lastAttemptedRevision":%q,
			"inventory":{"entries":[%s]},"conditions":[{"type":"Ready","status":"True","observedGeneration":3}]}}`, f.applied, f.attempted, inventory), nil
	case agentsPath:
		if f.agents == "" {
			return nil, errors.New("list was denied")
		}
		return []byte(f.agents), nil
	default:
		return nil, errors.New("unexpected read")
	}
}
