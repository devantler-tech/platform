package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAgentEffort(t *testing.T) {
	const own = "service.name=x,gen_ai.main_agent.id=agentic-engineer%2Fkturbine-low"
	for name, tc := range map[string]struct {
		attributes, table, want string
		refused                 bool
	}{
		"no table":             {"", "", "", false},
		"its own level":        {own, `{"agentic-engineer/kturbine-low":"low","agentic-engineer/other":"high"}`, "low", false},
		"another Agent's":      {own, `{"agentic-engineer/other":"high"}`, "", false},
		"a typo elsewhere":     {own, `{"agentic-engineer/kturbine-low":"low","agentic-engineer/other":"hihg"}`, "", true},
		"an empty level":       {own, `{"agentic-engineer/kturbine-low":""}`, "", true},
		"no namespace":         {own, `{"kturbine-low":"low"}`, "", true},
		"an empty table":       {own, `{}`, "", true},
		"not an object":        {own, `["low"]`, "", true},
		"an unnamed run":       {"service.name=x", `{"agentic-engineer/kturbine-low":"low"}`, "", true},
		"more than one object": {own, `{"agentic-engineer/kturbine-low":"low"} {}`, "", true},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := agentEffort(tc.attributes, tc.table)
			if (err != nil) != tc.refused || got != tc.want {
				t.Fatalf("got %q, %v", got, err)
			}
		})
	}
}

// The app-server is asked for the Agent's level, and the transcript names every
// level the turn ran at: what was asked for and what Codex wrote down.
func TestCodexRunsATurnAtItsAgentsLevel(t *testing.T) {
	const stream = `{"id":2,"result":{"thread":{"id":"root"},"model":"model-a","reasoningEffort":"xhigh"}}` + "\n" +
		`{"id":3,"result":{"turn":{"id":"main"}}}` + "\n" +
		`{"method":"turn/completed","params":{"threadId":"root","turn":{"id":"main","status":"completed"}}}` + "\n"
	for name, tc := range map[string]struct{ table, written, sent, want string }{
		"its own level":            {`{"ns/one":"low"}`, `"low"`, `"low"`, "low"},
		"the harness's":            {"", `"xhigh"`, "null", "xhigh"},
		"Codex ran another":        {`{"ns/one":"low"}`, `"medium"`, `"low"`, "low, medium"},
		"Codex wrote none down":    {`{"ns/one":"low"}`, `null`, `"low"`, "low, unknown"},
		"a level that is no level": {"", `"high effort"`, "null", "xhigh, unknown"},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("CODEX_HOME", home)
			t.Setenv("LANE_CODEX_CHECKOUT", "")
			t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "gen_ai.main_agent.id=ns%2Fone")
			t.Setenv(effortsVariable, tc.table)
			writeTestFile(t, filepath.Join(home, "sessions", "rollout-1-root.jsonl"),
				`{"type":"turn_context","payload":{"turn_id":"main","model":"model-a","effort":`+tc.written+`}}`+"\n")
			answers, asked := filepath.Join(home, "answers"), filepath.Join(home, "asked")
			writeTestFile(t, answers, stream)
			terminal, success, err := runCodex(t.Context(), []string{"sh", "-ec", `IFS= read -r request; printf %s "$request" >"$2"; cat "$1"`, "sh", answers, asked},
				strings.NewReader(nativeStart), &bytes.Buffer{}, io.Discard, "", &runRecord{})
			if err != nil || !success {
				t.Fatalf("the turn went wrong: %v", err)
			}
			sentRequest, err := os.ReadFile(asked)
			if err != nil {
				t.Fatal(err)
			}
			var request struct {
				Params struct {
					ThreadID string
					Effort   json.RawMessage
				}
			}
			if err := json.Unmarshal(sentRequest, &request); err != nil || request.Params.ThreadID != "root" {
				t.Fatalf("the turn's request was broken: %v", err)
			}
			if sent := string(request.Params.Effort); sent != tc.sent && (tc.sent != "null" || sent != "") {
				t.Fatalf("the app-server was asked for %s, want %s", sent, tc.sent)
			}
			var note struct{ Params struct{ Delta string } }
			first, _, _ := strings.Cut(string(terminal), "\n")
			if err := json.Unmarshal([]byte(first), &note); err != nil ||
				!strings.HasSuffix(note.Params.Delta, "\n[lane] this turn ran at "+tc.want+" effort\n") {
				t.Fatalf("got %q", note.Params.Delta)
			}
		})
	}
}

func TestAWrongLevelStopsTheRunBeforeCodexStarts(t *testing.T) {
	started := filepath.Join(t.TempDir(), "started")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "gen_ai.main_agent.id=ns%2Fone")
	t.Setenv(effortsVariable, `{"ns/one":"extreme"}`)
	_, success, err := runCodex(t.Context(), []string{"sh", "-c", `: >"$1"`, "sh", started}, nil, io.Discard, io.Discard, "", &runRecord{})
	if err == nil || success {
		t.Fatal("a level nobody knows was taken")
	}
	if found, _ := filepath.Glob(started); len(found) != 0 {
		t.Fatal("Codex was started")
	}
}
