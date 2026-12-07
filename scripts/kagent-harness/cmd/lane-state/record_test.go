package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Test values in the shape of the secrets a run can hold; none is a real credential.
const (
	claudeSession  = "0b6f5c1e-2d4a-4c8e-9f3b-7a1d2e3f4a5b"
	codexRoot      = "019aa1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b"
	codexChild     = "019aa1b2-c3d4-7e5f-8a9b-ffeeddccbbaa"
	signInToken    = "sk-ant-oat01-NotARealTokenButShapedLikeOne_0123456789"
	keyShapedValue = "sk-ant-api03-AlsoNotReal-abcdefABCDEF"
	recordAgent    = "agentic-engineer/agentic-engineer-claude-subscription"
)

// serveRuns is the store's runs/ folder, which no lease fences: a folder is
// made with MKCOL, a file written with PUT, and a folder listed one level deep
// with PROPFIND or removed with DELETE.
func (s *testStore) serveRuns(w http.ResponseWriter, r *http.Request) {
	if s.runs == nil {
		s.runs = map[string][]byte{}
	}
	parent := r.URL.Path[:strings.LastIndex(strings.TrimSuffix(r.URL.Path, "/"), "/")+1]
	switch r.Method {
	case "MKCOL":
		if _, there := s.runs[r.URL.Path]; there {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if _, there := s.runs[parent]; !there && r.URL.Path != runsFolder {
			w.WriteHeader(http.StatusConflict)
			return
		}
		s.runs[r.URL.Path] = nil
		w.WriteHeader(http.StatusCreated)
	case http.MethodPut:
		if _, there := s.runs[parent]; !there || s.failRecord || r.Header.Get("If") != "" {
			w.WriteHeader(http.StatusConflict)
			return
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		s.runs[r.URL.Path] = data
		s.recorded = append(s.recorded, r.URL.Path)
		w.WriteHeader(http.StatusCreated)
	case "PROPFIND":
		if r.Header.Get("Depth") != "1" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var body strings.Builder
		body.WriteString(`<?xml version="1.0" encoding="UTF-8"?><D:multistatus xmlns:D="DAV:">`)
		for name := range s.runs {
			rest, below := strings.CutPrefix(name, r.URL.Path)
			if name == r.URL.Path || (below && !strings.Contains(strings.TrimSuffix(rest, "/"), "/")) {
				fmt.Fprintf(&body, "<D:response><D:href>%s</D:href></D:response>", name)
			}
		}
		body.WriteString("</D:multistatus>")
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = io.WriteString(w, body.String())
	case http.MethodDelete:
		for name := range s.runs {
			if strings.HasPrefix(name, r.URL.Path) {
				delete(s.runs, name)
			}
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// recordFile is the one file the store holds under runs/ whose path starts with
// prefix and goes no deeper.
func (s *testStore) recordFile(t *testing.T, prefix string) (string, string) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	var found []string
	for name := range s.runs {
		if rest, below := strings.CutPrefix(name, prefix); below && !strings.Contains(rest, "/") {
			found = append(found, name)
		}
	}
	if len(found) != 1 {
		t.Fatalf("the store holds %d files starting %s, want 1: %v", len(found), prefix, found)
	}
	return found[0], string(s.runs[found[0]])
}

func recording(t *testing.T) {
	t.Helper()
	previous := recordRuns
	recordRuns = true
	t.Cleanup(func() { recordRuns = previous })
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "gen_ai.main_agent.id="+strings.ReplaceAll(recordAgent, "/", "%2F"))
}

func writeTestFile(t *testing.T, file, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

// claudeHome lays out Claude Code's transcript of claudeSession and two
// subagents, one with a name the reader would not take.
func claudeHome(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", signInToken)
	project := filepath.Join(home, "projects", "-data-workspace-monorepo")
	writeTestFile(t, filepath.Join(project, claudeSession+".jsonl"),
		`{"type":"user","sessionId":"`+claudeSession+`","message":"env shows `+signInToken+`"}`+"\n"+
			`{"type":"assistant","message":"a key `+keyShapedValue+` and the end"}`+"\n")
	writeTestFile(t, filepath.Join(project, claudeSession, "subagents", "agent-a62b6e7432d38316a.jsonl"), `{"type":"assistant"}`+"\n")
	writeTestFile(t, filepath.Join(project, claudeSession, "subagents", "notes.jsonl"), `{"type":"assistant"}`+"\n")
}

func claudeTurn(subtype string) string {
	return `printf '%s\n' '{"type":"system","subtype":"init","session_id":"` + claudeSession + `"}' ` +
		`'{"type":"result","subtype":"` + subtype + `","is_error":false,"result":"Run report: one PR merged.","total_cost_usd":1.25,"num_turns":7,"duration_ms":61000,"session_id":"` + claudeSession + `"}'`
}

func TestAClaudeRunLeavesItsRecordInTheRoleStore(t *testing.T) {
	recording(t)
	claudeHome(t)
	store := newTestStore(t)
	before := time.Now().UTC()
	if err := run(t.Context(), store.url, []string{"sh", "-ec", claudeTurn("success")}, nil, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	folder := runsFolder + before.Format("2006-01-02") + "/"
	transcript, content := store.recordFile(t, folder+"transcript-")
	stamp := strings.TrimSuffix(strings.TrimPrefix(transcript, folder+"transcript-"), ".jsonl")
	if !validStamp(stamp) {
		t.Fatalf("the transcript is not named after the run's start: %s", transcript)
	}
	if strings.Contains(content, signInToken) || strings.Contains(content, keyShapedValue) ||
		strings.Count(content, redacted) != 2 || !strings.Contains(content, `"sessionId":"`+claudeSession+`"`) {
		t.Fatalf("the transcript was not saved whole and redacted: %q", content)
	}
	subagent := folder + "transcript-" + stamp + "/agent-a62b6e7432d38316a.jsonl"
	if _, saved := store.runs[subagent]; !saved {
		t.Fatalf("the subagent's transcript was not saved: %v", store.recorded)
	}
	report := string(store.runs[folder+"report-"+stamp+".md"])
	for _, want := range []string{
		"- Agent: " + recordAgent, "- Harness: claude-code", "- Outcome: completed",
		"- Session: " + claudeSession, "- Transcript: transcript-" + stamp + ".jsonl",
		"- Subagent transcripts: 1", "- Cost Claude Code reported (USD): 1.2500", "- Model turns: 7",
		"A subagent transcript with an unexpected name was left out.", "## Final message\n\nRun report: one PR merged.\n",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("the report lacks %q:\n%s", want, report)
		}
	}
	if last := store.recorded[len(store.recorded)-1]; last != folder+"report-"+stamp+".md" || len(store.recorded) != 3 {
		t.Fatalf("the report was not written last, after the two transcripts: %v", store.recorded)
	}
	if store.writes != 0 || store.releases != 1 {
		t.Fatalf("writes=%d releases=%d: the record changed the memory's lease", store.writes, store.releases)
	}
}

func validStamp(stamp string) bool {
	_, err := time.Parse("150405", stamp)
	return err == nil && len(stamp) == 6
}

func TestAFailedRunStillLeavesItsRecord(t *testing.T) {
	recording(t)
	claudeHome(t)
	store := newTestStore(t)
	err := run(t.Context(), store.url, []string{"sh", "-ec", claudeTurn("error_max_turns")}, nil, io.Discard, io.Discard)
	if err != nil {
		t.Fatalf("a failed turn whose result was passed on is no lane-state error: %v", err)
	}
	_, report := store.recordFile(t, runsFolder+time.Now().UTC().Format("2006-01-02")+"/report-")
	if !strings.Contains(report, "- Outcome: failed\n") || !strings.Contains(report, "- Claude Code result: error_max_turns") {
		t.Fatalf("the report does not say the run failed:\n%s", report)
	}
}

func TestARunWhoseRecordWasNotSavedDoesNotReportSuccess(t *testing.T) {
	recording(t)
	claudeHome(t)
	store := newTestStore(t)
	store.failRecord = true
	var output strings.Builder
	script := `printf change >"$LANE_MEMORY_DIR/cursor"; ` + claudeTurn("success")
	err := run(t.Context(), store.url, []string{"sh", "-ec", script}, nil, &output, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "record the run") {
		t.Fatalf("got %v, want the record's failure", err)
	}
	if strings.Contains(output.String(), `"type":"result"`) {
		t.Fatal("the run reported success without its record")
	}
	if store.writes != 1 || store.releases != 1 || store.endless {
		t.Fatalf("writes=%d releases=%d endless=%v: the memory was not saved and released first", store.writes, store.releases, store.endless)
	}
}

func TestARunWithoutATranscriptStillLeavesItsReport(t *testing.T) {
	recording(t)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	store := newTestStore(t)
	script := `printf '%s\n' '{"type":"result","subtype":"success","result":"done"}'`
	if err := run(t.Context(), store.url, []string{"sh", "-ec", script}, nil, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(store.recorded) != 1 {
		t.Fatalf("want only the report, got %v", store.recorded)
	}
	_, report := store.recordFile(t, runsFolder+time.Now().UTC().Format("2006-01-02")+"/report-")
	if !strings.Contains(report, "- Transcript: none\n") || !strings.Contains(report, "## Not recorded\n\n- The run's stream named no session") {
		t.Fatalf("the report does not say what is missing:\n%s", report)
	}
}

func TestACodexRunRecordsItsRolloutAndItsSubagents(t *testing.T) {
	recording(t)
	f := newSignInFixture(t, storedSignIn)
	day := filepath.Join(f.home, "sessions", "2026", "12", "07")
	writeTestFile(t, filepath.Join(day, "rollout-2026-12-07T21-50-03-"+codexRoot+".jsonl"),
		`{"type":"session_meta","payload":{"id":"`+codexRoot+`"}}`+"\n"+`{"type":"event_msg","payload":{"message":"cat shows new-refresh and stored-access"}}`+"\n")
	writeTestFile(t, filepath.Join(day, "rollout-2026-12-07T21-51-00-"+codexChild+".jsonl"), `{"type":"session_meta"}`+"\n")
	script := refreshSignIn + `
		IFS= read -r request
		printf '%s\n' '{"jsonrpc":"2.0","id":3,"result":{"turn":{"id":"main"}}}' \
		  '{"jsonrpc":"2.0","method":"item/completed","params":{"threadId":"` + codexChild + `","turnId":"t","item":{"type":"agentMessage","text":"child says"}}}' \
		  '{"jsonrpc":"2.0","method":"item/completed","params":{"threadId":"` + codexRoot + `","turnId":"main","item":{"type":"agentMessage","text":"Run report: nothing on fire."}}}' \
		  '{"jsonrpc":"2.0","method":"turn/completed","params":{"threadId":"` + codexRoot + `","turn":{"id":"main","status":"completed"}}}'
	`
	start := `{"jsonrpc":"2.0","id":3,"method":"turn/start","params":{"threadId":"` + codexRoot + `","input":[]}}` + "\n"
	var output strings.Builder
	args := []string{"--codex-stdio", "--sign-in", f.signIn.url, "sh", "-ec", script}
	if err := run(t.Context(), f.memory.url, args, strings.NewReader(start), &output, io.Discard); err != nil {
		t.Fatal(err)
	}
	folder := runsFolder + time.Now().UTC().Format("2006-01-02") + "/"
	transcript, content := f.memory.recordFile(t, folder+"transcript-")
	if strings.Contains(content, "new-refresh") || strings.Contains(content, "stored-access") || strings.Count(content, redacted) != 2 {
		t.Fatalf("the rollout kept the sign-in's tokens: %q", content)
	}
	stamp := strings.TrimSuffix(strings.TrimPrefix(transcript, folder+"transcript-"), ".jsonl")
	child := folder + "transcript-" + stamp + "/agent-" + strings.ReplaceAll(codexChild, "-", "") + ".jsonl"
	if _, saved := f.memory.runs[child]; !saved {
		t.Fatalf("the subagent thread's rollout was not saved: %v", f.memory.recorded)
	}
	report := string(f.memory.runs[folder+"report-"+stamp+".md"])
	for _, want := range []string{"- Harness: codex", "- Outcome: completed", "- Session: " + codexRoot,
		"- Subagent transcripts: 1", "- Codex turn status: completed", "## Final message\n\nRun report: nothing on fire.\n"} {
		if !strings.Contains(report, want) {
			t.Errorf("the report lacks %q:\n%s", want, report)
		}
	}
	if f.signIn.runs != nil {
		t.Fatal("the record went to the sign-in's store")
	}
	f.assertCleaned(t)
}

func TestASessionOfTheNativeHarnessRecordsNothing(t *testing.T) {
	recording(t)
	store := newTestStore(t)
	var output strings.Builder
	if err := run(t.Context(), store.url, []string{"--session"}, strings.NewReader("save\n"), &output, io.Discard); err != nil {
		t.Fatal(err)
	}
	if store.runs != nil {
		t.Fatalf("a native session wrote to runs/: %v", store.recorded)
	}
}

func TestARecordRemovesOnlyRecordsPastTheirTime(t *testing.T) {
	recording(t)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	store := newTestStore(t)
	today := time.Now().UTC()
	old := today.AddDate(0, 0, -runRetentionDays-1).Format("2006-01-02")
	kept := today.AddDate(0, 0, -runRetentionDays).Format("2006-01-02")
	store.runs = map[string][]byte{
		runsFolder:             nil,
		runsFolder + old + "/": nil, runsFolder + old + "/report.md": []byte("old"),
		runsFolder + kept + "/": nil, runsFolder + kept + "/report.md": []byte("kept"),
		runsFolder + "notes/": nil, runsFolder + "notes.md": []byte("not a run"),
	}
	script := `printf '%s\n' '{"type":"result","subtype":"success","result":"done"}'`
	if err := run(t.Context(), store.url, []string{"sh", "-ec", script}, nil, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	var left []string
	for name := range store.runs {
		left = append(left, name)
	}
	slices.Sort(left)
	for _, name := range []string{runsFolder + old + "/", runsFolder + old + "/report.md"} {
		if slices.Contains(left, name) {
			t.Errorf("%s outlived its time: %v", name, left)
		}
	}
	for _, name := range []string{runsFolder + kept + "/report.md", runsFolder + "notes/", runsFolder + "notes.md"} {
		if !slices.Contains(left, name) {
			t.Errorf("%s was removed: %v", name, left)
		}
	}
}

func TestTheRedactorDropsKeyShapesAndTheRunsSecrets(t *testing.T) {
	r := newRedactor("short", "access-token-value", "access-token-value-longer", "")
	got := r.text("a access-token-value-longer b access-token-value c short " + keyShapedValue)
	if got != "a [redacted] b [redacted] c short [redacted]" {
		t.Fatalf("got %q", got)
	}
}
