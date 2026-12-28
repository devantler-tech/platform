package main

import (
	"encoding/json"
	"io"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// savedRow is the one row the store holds.
func (s *testStore) savedRow(t *testing.T) runRow {
	t.Helper()
	name, content := s.recordFile(t, rowsFolder)
	stamp := strings.TrimSuffix(strings.TrimPrefix(name, rowsFolder), ".json")
	if _, err := time.Parse("2006-01-02-150405", stamp); err != nil {
		t.Fatalf("the row is not named after the run's start: %s", name)
	}
	var row runRow
	decoder := json.NewDecoder(strings.NewReader(content))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&row); err != nil || strings.Count(content, "\n") != 1 || !strings.HasSuffix(content, "}\n") {
		t.Fatalf("not one row (%v): %q", err, content)
	}
	if row.Started.Format("2006-01-02-150405") != stamp {
		t.Fatalf("the row says it started %s, its name %s", row.Started, stamp)
	}
	return row
}

func TestAClaudeRunLeavesItsRow(t *testing.T) {
	recording(t)
	claudeHome(t)
	t.Setenv("CLAUDE_CODE_EFFORT_LEVEL", "high")
	used := `"modelUsage":{"model-b":{"inputTokens":1,"cacheReadInputTokens":2,"cacheCreationInputTokens":3,"outputTokens":4},` +
		`"model-a[1m]":{"inputTokens":10,"cacheReadInputTokens":20,"cacheCreationInputTokens":30,"outputTokens":40}}`
	for name, tc := range map[string]struct {
		usage, subtype string
		args           []string
		outcome        string
		models         []string
		tokens         *runTokens
	}{
		"whole":        {used, "success", nil, "completed", []string{"model-a[1m]", "model-b"}, &runTokens{11, 22, 33, 44}},
		"failed":       {used, "error_during_execution", nil, "failed", []string{"model-a[1m]", "model-b"}, &runTokens{11, 22, 33, 44}},
		"resumed":      {used, "success", []string{"--resume"}, "completed", []string{"model-a[1m]", "model-b"}, nil},
		"a part":       {`"modelUsage":{"model-a":{"inputTokens":10}}`, "success", nil, "completed", []string{"model-a"}, nil},
		"an odd model": {`"modelUsage":{"what a run wrote":{}}`, "success", nil, "completed", []string{"unknown"}, nil},
		"no figures":   {`"modelUsage":null`, "success", nil, "completed", nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			store := newTestStore(t)
			script := `printf '%s\n' '{"type":"result","subtype":"` + tc.subtype + `","result":"private words",` + tc.usage + `,"session_id":"` + claudeSession + `"}'`
			if err := run(t.Context(), store.url, append([]string{"sh", "-ec", script, "sh"}, tc.args...), nil, io.Discard, io.Discard); err != nil {
				t.Fatal(err)
			}
			row := store.savedRow(t)
			want := runRow{Schema: "lane-run/v1", Agent: recordAgent, Harness: harnessClaude, Models: tc.models, Efforts: []string{"high"},
				Started: row.Started, Seconds: row.Seconds, Outcome: tc.outcome, Tokens: tc.tokens}
			if !reflect.DeepEqual(row, want) {
				t.Fatalf("got %+v, want %+v", row, want)
			}
		})
	}
}

func TestACodexRunLeavesItsRow(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	t.Setenv("LANE_CODEX_CHECKOUT", "")
	writeTestFile(t, filepath.Join(home, "sessions", "2026", "12", "26", "rollout-2026-12-26T00-00-00-root.jsonl"),
		`{"type":"turn_context","payload":{"turn_id":"main","model":"model-a","effort":"xhigh"}}`+"\n")
	stream := filepath.Join(home, "stream")
	writeTestFile(t, stream, strings.Join([]string{
		`{"jsonrpc":"2.0","id":2,"result":{"thread":{"id":"root"},"model":"model-a","reasoningEffort":"xhigh"}}`,
		`{"jsonrpc":"2.0","id":3,"result":{"turn":{"id":"main"}}}`,
		`{"jsonrpc":"2.0","method":"thread/tokenUsage/updated","params":{"threadId":"root","turnId":"main","tokenUsage":{"total":{"inputTokens":10},"last":{"inputTokens":10,"cachedInputTokens":6,"outputTokens":2}}}}`,
		`{"jsonrpc":"2.0","method":"turn/completed","params":{"threadId":"root","turn":{"id":"main","status":"completed"}}}`,
	}, "\n")+"\n")
	record := &runRecord{}
	if _, success, err := runCodex(t.Context(), []string{"sh", "-ec", `IFS= read -r request; cat "$1"`, "sh", stream},
		strings.NewReader(nativeStart), io.Discard, io.Discard, t.TempDir(), record); err != nil || !success {
		t.Fatalf("the turn went wrong: %v", err)
	}
	row := record.row()
	if row.Harness != harnessCodex || !reflect.DeepEqual(row.Models, []string{"model-a"}) || !reflect.DeepEqual(row.Efforts, []string{"xhigh"}) ||
		!reflect.DeepEqual(row.Tokens, &runTokens{Input: 4, Cached: 6, Output: 2}) {
		t.Fatalf("got %+v", row)
	}
}

// A role's oldest records are removed to make room. Its rows stay.
func TestRowsOutliveTheRecordsOfTheirRuns(t *testing.T) {
	recording(t)
	claudeHome(t)
	budget(t, 600)
	store := newTestStore(t)
	store.seedRun(t, runsFolder+"2020-01-02/report-030405.md", 900)
	store.seedRun(t, rowsFolder+"2020-01-02-030405.json", 100)
	if err := run(t.Context(), store.url, []string{"sh", "-ec", claudeTurn("success")}, nil, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	files := store.runFiles(t)
	if _, kept := files[runsFolder+"2020-01-02/"]; kept {
		t.Fatal("the old record was kept")
	}
	if len(files[rowsFolder+"2020-01-02-030405.json"]) != 100 {
		t.Fatal("the old row is gone")
	}
}
