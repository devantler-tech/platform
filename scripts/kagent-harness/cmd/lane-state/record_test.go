package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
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
	recordSession  = "019a4620-b570-4f70-8ca9-c4f3e51a0ce1"
	// A line of the role's private findings, as Markdown and as JSON writes it.
	privateFinding     = `Weak spot: the "door" & <gate> is open`
	privateFindingJSON = `Weak spot: the \"door\" & <gate> is open`
)

// serveRuns is the store's runs/ folder, which no lease fences. A real WebDAV
// handler serves it; the store notes each file written and can refuse writes
// or answer a listing that leaves runs/ out.
func (s *testStore) serveRuns(w http.ResponseWriter, r *http.Request) {
	refuseReport := s.failReport && strings.HasPrefix(path.Base(r.URL.Path), "report-")
	if r.Method == http.MethodPut && (s.failRecord || refuseReport || r.Header.Get("If") != "") {
		w.WriteHeader(http.StatusConflict)
		return
	}
	if r.Method == "PROPFIND" && s.badListing {
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><D:multistatus xmlns:D="DAV:"></D:multistatus>`)
		return
	}
	answer := &statusWriter{ResponseWriter: w, status: http.StatusOK}
	s.runsServer.ServeHTTP(answer, r)
	if r.Method == http.MethodPut && answer.status == http.StatusCreated && !strings.HasPrefix(r.URL.Path, rowsFolder) {
		s.recorded = append(s.recorded, r.URL.Path)
		s.record("record " + r.URL.Path)
	}
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

// runFiles is what the store holds under runs/, by path, with each folder
// ending in / and each .gz file unpacked.
func (s *testStore) runFiles(t *testing.T) map[string]string {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	found := map[string]string{}
	var walk func(name string)
	walk = func(name string) {
		file, err := s.runs.OpenFile(context.Background(), name, os.O_RDONLY, 0)
		if os.IsNotExist(err) && name+"/" == runsFolder {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = file.Close() }()
		info, err := file.Stat()
		if err != nil {
			t.Fatal(err)
		}
		if !info.IsDir() {
			data, err := io.ReadAll(file)
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasSuffix(name, ".gz") {
				data = gunzip(t, name, data)
			}
			found[name] = string(data)
			return
		}
		found[name+"/"] = ""
		children, err := file.Readdir(-1)
		if err != nil {
			t.Fatal(err)
		}
		for _, child := range children {
			walk(path.Join(name, child.Name()))
		}
	}
	walk(strings.TrimSuffix(runsFolder, "/"))
	return found
}

func gunzip(t *testing.T, name string, data []byte) []byte {
	t.Helper()
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("%s is not gzip: %v", name, err)
	}
	plain, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("%s is not whole gzip: %v", name, err)
	}
	return plain
}

// recordFile is the one file the store holds under runs/ whose path starts with
// prefix and goes no deeper.
func (s *testStore) recordFile(t *testing.T, prefix string) (string, string) {
	t.Helper()
	files := s.runFiles(t)
	var found []string
	for name := range files {
		if rest, below := strings.CutPrefix(name, prefix); below && rest != "" && !strings.Contains(rest, "/") {
			found = append(found, name)
		}
	}
	if len(found) != 1 {
		t.Fatalf("the store holds %d files starting %s, want 1: %v", len(found), prefix, found)
	}
	return found[0], files[found[0]]
}

// seedRun puts a file of size bytes under runs/, as an earlier run left it.
func (s *testStore) seedRun(t *testing.T, name string, size int) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx := context.Background()
	parts := strings.Split(strings.Trim(path.Dir(name), "/"), "/")
	for i := range parts {
		folder := "/" + strings.Join(parts[:i+1], "/")
		if err := s.runs.Mkdir(ctx, folder, 0700); err != nil && !os.IsExist(err) {
			t.Fatal(err)
		}
	}
	file, err := s.runs.OpenFile(ctx, name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write(bytes.Repeat([]byte("x"), size)); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func recording(t *testing.T) {
	t.Helper()
	previous := recordRuns
	recordRuns = true
	t.Cleanup(func() { recordRuns = previous })
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "gen_ai.main_agent.id="+strings.ReplaceAll(recordAgent, "/", "%2F"))
	t.Setenv(kagentSession, recordSession)
}

func budget(t *testing.T, size int64) {
	t.Helper()
	previous := recordBudget
	recordBudget = size
	t.Cleanup(func() { recordBudget = previous })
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
// subagents, one with a name the reader would not take. It returns the
// session's project folder.
func claudeHome(t *testing.T) string {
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
	return project
}

func claudeTurn(subtype string) string {
	return `printf '%s\n' '{"type":"system","subtype":"init","session_id":"` + claudeSession + `"}' ` +
		`'{"type":"result","subtype":"` + subtype + `","is_error":false,"result":"Run report: one PR merged.","total_cost_usd":1.25,"num_turns":7,"duration_ms":61000,"session_id":"` + claudeSession + `"}'`
}

const doneTurn = `printf '%s\n' '{"type":"result","subtype":"success","result":"done"}'`

func today() string { return time.Now().UTC().Format("2006-01-02") }

func TestAClaudeRunLeavesItsRecordInTheRoleStore(t *testing.T) {
	recording(t)
	claudeHome(t)
	store := newTestStore(t)
	store.log = &eventLog{}
	script := `printf change >"$LANE_MEMORY_DIR/cursor"; ` + claudeTurn("success")
	if err := run(t.Context(), store.url, []string{"sh", "-ec", script}, nil, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	folder := runsFolder + today() + "/"
	transcript, content := store.recordFile(t, folder+"transcript-")
	stamp := strings.TrimSuffix(strings.TrimPrefix(transcript, folder+"transcript-"), ".jsonl.gz")
	if !validStamp(stamp) {
		t.Fatalf("the transcript is not named after the run's start: %s", transcript)
	}
	if strings.Contains(content, signInToken) || strings.Contains(content, keyShapedValue) ||
		strings.Count(content, redacted) != 2 || !strings.Contains(content, `"sessionId":"`+claudeSession+`"`) {
		t.Fatalf("the transcript was not saved whole and redacted: %q", content)
	}
	files := store.runFiles(t)
	subagent := folder + "transcript-" + stamp + "/agent-a62b6e7432d38316a.jsonl.gz"
	if files[subagent] != `{"type":"assistant"}`+"\n" {
		t.Fatalf("the subagent's transcript was not saved: %v", store.recorded)
	}
	report := files[folder+"report-"+stamp+".md"]
	for _, want := range []string{
		"- Agent: " + recordAgent, "- kagent session: " + recordSession + "\n", "- Harness: claude-code", "- Outcome: completed",
		"- Session: " + claudeSession, "- Transcript: transcript-" + stamp + ".jsonl.gz",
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
	// The record waits for the memory: saved, then released, then recorded.
	events := store.log.list()
	saved, released := slices.Index(events, "memory save"), slices.Index(events, "memory release")
	recorded := slices.IndexFunc(events, func(event string) bool { return strings.HasPrefix(event, "memory record ") })
	if saved < 0 || released < saved || recorded < released {
		t.Fatalf("the record did not wait for the memory's save and release: %v", events)
	}
	if store.writes != 1 || store.releases != 1 {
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
	_, report := store.recordFile(t, runsFolder+today()+"/report-")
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
	if !strings.Contains(err.Error(), "record the run's row") {
		t.Fatalf("got %v, want the row upload error too", err)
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
	if err := run(t.Context(), store.url, []string{"sh", "-ec", doneTurn}, nil, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(store.recorded) != 1 {
		t.Fatalf("want only the report, got %v", store.recorded)
	}
	_, report := store.recordFile(t, runsFolder+today()+"/report-")
	if !strings.Contains(report, "- Transcript: none\n") || !strings.Contains(report, "## Not recorded\n\n- The run's stream named no session") {
		t.Fatalf("the report does not say what is missing:\n%s", report)
	}
}

// A transcript that is a link is not followed: the run still ends well and
// its report says why the transcript is missing.
func TestALinkInTheTranscriptsPlaceIsNotFollowed(t *testing.T) {
	recording(t)
	project := claudeHome(t)
	transcript := filepath.Join(project, claudeSession+".jsonl")
	elsewhere := filepath.Join(t.TempDir(), "elsewhere.jsonl")
	writeTestFile(t, elsewhere, `{"type":"user","message":"not the run's"}`+"\n")
	if err := os.Remove(transcript); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, transcript); err != nil {
		t.Fatal(err)
	}
	store := newTestStore(t)
	if err := run(t.Context(), store.url, []string{"sh", "-ec", claudeTurn("success")}, nil, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(store.recorded) != 1 {
		t.Fatalf("want only the report, got %v", store.recorded)
	}
	_, report := store.recordFile(t, runsFolder+today()+"/report-")
	if !strings.Contains(report, "- Transcript: none\n") || !strings.Contains(report, "is not a plain file.") {
		t.Fatalf("the report does not say the transcript was a link:\n%s", report)
	}
}

// The role's private findings stay out of the record, in the transcript as
// JSON writes them and in the report as the run wrote them.
func TestARecordLeavesOutThePrivateFindings(t *testing.T) {
	recording(t)
	project := claudeHome(t)
	writeTestFile(t, filepath.Join(project, claudeSession+".jsonl"),
		`{"type":"user","sessionId":"`+claudeSession+`","message":"read: `+privateFindingJSON+`; short one"}`+"\n")
	store := newTestStore(t)
	script := `cat >"$LANE_MEMORY_DIR/private-findings.md" <<'EOF'
# Private
- ` + privateFinding + `
- short one
EOF
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"Found: ` + privateFindingJSON + `","session_id":"` + claudeSession + `"}'`
	if err := run(t.Context(), store.url, []string{"sh", "-ec", script}, nil, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	folder := runsFolder + today() + "/"
	_, transcript := store.recordFile(t, folder+"transcript-")
	if strings.Contains(transcript, "door") || !strings.Contains(transcript, "read: "+redacted+"; short one") {
		t.Fatalf("the transcript kept the private finding, or lost more: %q", transcript)
	}
	_, report := store.recordFile(t, folder+"report-")
	if strings.Contains(report, "door") || !strings.Contains(report, "Found: "+redacted+"\n") {
		t.Fatalf("the report kept the private finding:\n%s", report)
	}
}

// kagent closes Codex's input when it cancels a run and kills the run four
// seconds later, before the transcript of a long run is uploaded.
func TestARunKilledDuringItsTranscriptHasLeftItsReport(t *testing.T) {
	recording(t)
	claudeHome(t)
	store := newTestStore(t)
	if err := run(t.Context(), store.url, []string{"sh", "-ec", claudeTurn("error_during_execution")}, nil, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if first := path.Base(store.recorded[0]); !strings.HasPrefix(first, "report-") {
		t.Fatalf("the report was not written before the transcripts: %v", store.recorded)
	}
	_, report := store.recordFile(t, runsFolder+today()+"/report-")
	if strings.Contains(report, unsavedTranscript) || !strings.Contains(report, "- Transcript: transcript-") {
		t.Fatalf("the finished record does not name its transcript:\n%s", report)
	}
}

// A stopped run is killed seconds later, so it leaves its report alone.
func TestAStoppedRunLeavesOnlyItsReport(t *testing.T) {
	recording(t)
	claudeHome(t)
	store := newTestStore(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	script := `printf '%s\n' '{"type":"system","subtype":"init","session_id":"` + claudeSession + `"}'; echo stop >&2; exec sleep 30`
	err := run(ctx, store.url, []string{"sh", "-ec", script}, nil, io.Discard, cancelOnWrite(cancel))
	if err == nil {
		t.Fatal("a stopped run reported success")
	}
	if len(store.recorded) != 1 {
		t.Fatalf("want only the report, got %v", store.recorded)
	}
	_, report := store.recordFile(t, runsFolder+today()+"/report-")
	if !strings.Contains(report, "- Outcome: cancelled\n") || !strings.Contains(report, "The run was told to stop, so it saved this report and no transcript.") {
		t.Fatalf("the report does not say the run was stopped:\n%s", report)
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
	folder := runsFolder + today() + "/"
	transcript, content := f.memory.recordFile(t, folder+"transcript-")
	if strings.Contains(content, "new-refresh") || strings.Contains(content, "stored-access") || strings.Count(content, redacted) != 2 {
		t.Fatalf("the rollout kept the sign-in's tokens: %q", content)
	}
	stamp := strings.TrimSuffix(strings.TrimPrefix(transcript, folder+"transcript-"), ".jsonl.gz")
	files := f.memory.runFiles(t)
	child := folder + "transcript-" + stamp + "/agent-" + strings.ReplaceAll(codexChild, "-", "") + ".jsonl.gz"
	if _, saved := files[child]; !saved {
		t.Fatalf("the subagent thread's rollout was not saved: %v", f.memory.recorded)
	}
	report := files[folder+"report-"+stamp+".md"]
	for _, want := range []string{"- Harness: codex", "- Outcome: completed", "- Session: " + codexRoot,
		"- Subagent transcripts: 1", "- Codex turn status: completed", "## Final message\n\nRun report: nothing on fire.\n"} {
		if !strings.Contains(report, want) {
			t.Errorf("the report lacks %q:\n%s", want, report)
		}
	}
	// The record waits for the sign-in too: it is saved after both leases end.
	events := f.log.list()
	memoryReleased, signInReleased := slices.Index(events, "memory release"), slices.Index(events, "sign-in release")
	recorded := slices.IndexFunc(events, func(event string) bool { return strings.HasPrefix(event, "memory record ") })
	if memoryReleased < 0 || signInReleased < 0 || recorded < memoryReleased || recorded < signInReleased {
		t.Fatalf("the record did not wait for both leases: %v", events)
	}
	if len(f.signIn.recorded) != 0 || len(f.signIn.runFiles(t)) != 0 {
		t.Fatal("the record went to the sign-in's store")
	}
	f.assertCleaned(t)
}

func TestACodexRunNotesTheSubagentsItLeftOut(t *testing.T) {
	t.Setenv("CODEX_HOME", t.TempDir())
	record := &runRecord{Harness: harnessCodex, Session: codexRoot}
	for i := range maxChildThreads + 2 {
		record.addChild(fmt.Sprintf("019aa1b2-c3d4-7e5f-8a9b-%012x", i))
	}
	record.addChild(codexRoot)
	if len(record.Children) != maxChildThreads || record.droppedChildren != 2 {
		t.Fatalf("kept %d threads and dropped %d", len(record.Children), record.droppedChildren)
	}
	_, _, problems := record.locate()
	if !slices.Contains(problems, fmt.Sprintf("2 subagent threads past the first %d were left out.", maxChildThreads)) {
		t.Fatalf("the report would not say threads were left out: %v", problems)
	}
}

// The provider's text for a refused turn: a link and a reset time, none of
// which the report repeats.
const refusalText = `Usage limit hit. Visit https://chatgpt.com/settings/usage or try again at Dec 11th, 2026 4:33 PM.`

// A subscription run the provider refused says why in its report, by Codex's
// class for the refusal and never in the provider's words.
func TestARefusedCodexRunSaysWhyInItsReport(t *testing.T) {
	recording(t)
	f := newSignInFixture(t, storedSignIn)
	script := `
		IFS= read -r request
		printf '%s\n' '{"jsonrpc":"2.0","id":3,"result":{"turn":{"id":"main"}}}' \
		  '{"jsonrpc":"2.0","method":"error","params":{"threadId":"root","turnId":"main","willRetry":false,"error":{"message":"` + refusalText + `","codexErrorInfo":"usageLimitExceeded"}}}' \
		  '{"jsonrpc":"2.0","method":"turn/completed","params":{"threadId":"root","turn":{"id":"main","status":"failed","error":{"message":"` + refusalText + `","codexErrorInfo":"usageLimitExceeded","additionalDetails":null}}}}'
	`
	output, err := f.run(t.Context(), script, io.Discard)
	if err != nil {
		t.Fatalf("a refused turn whose result was passed on is no lane-state error: %v", err)
	}
	if !strings.Contains(output, `"status":"failed"`) {
		t.Fatalf("the refused turn's result was not passed on: %q", output)
	}
	_, report := f.memory.recordFile(t, runsFolder+today()+"/report-")
	for _, want := range []string{"- Outcome: failed\n", "- Codex turn status: failed\n", "- Codex error: usage_limit_exceeded\n"} {
		if !strings.Contains(report, want) {
			t.Errorf("the report lacks %q:\n%s", want, report)
		}
	}
	for _, text := range []string{"chatgpt.com", "try again", "Usage limit hit"} {
		if strings.Contains(report, text) {
			t.Errorf("the report repeats the provider's text %q:\n%s", text, report)
		}
	}
	f.assertCleaned(t)
}

// Only a turn that did not complete names an error class, and only the class
// Codex gave it.
func TestOnlyATurnThatDidNotCompleteNamesItsCodexError(t *testing.T) {
	for _, tc := range []struct{ name, turn, want string }{
		{"refused", `"status":"failed","error":{"message":"x","codexErrorInfo":"usageLimitExceeded"}`, "usage_limit_exceeded"},
		{"interrupted", `"status":"interrupted","error":{"message":"x","codexErrorInfo":"serverOverloaded"}`, "server_overloaded"},
		{"variant with fields", `"status":"failed","error":{"message":"x","codexErrorInfo":{"httpConnectionFailed":{"httpStatusCode":502}}}`, "http_connection_failed"},
		{"failed without an error", `"status":"failed"`, ""},
		{"failed without a class", `"status":"failed","error":{"message":"x","codexErrorInfo":null}`, ""},
		{"completed", `"status":"completed","error":{"message":"x","codexErrorInfo":"usageLimitExceeded"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frames := `{"jsonrpc":"2.0","id":3,"result":{"turn":{"id":"main"}}}` + "\n" +
				`{"jsonrpc":"2.0","method":"turn/completed","params":{"threadId":"root","turn":{"id":"main",` + tc.turn + `}}}` + "\n"
			record := &runRecord{}
			invocation := &codexInvocation{threadID: "root", startID: "3"}
			if _, _, err := readCodex(strings.NewReader(frames), io.Discard, invocation, io.Discard, func() {}, record, nil); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, fact := range record.Facts {
				if class, ok := strings.CutPrefix(fact, "Codex error: "); ok {
					got = append(got, class)
				}
			}
			if want := []string{tc.want}; (tc.want == "" && len(got) != 0) || (tc.want != "" && !slices.Equal(got, want)) {
				t.Fatalf("got the Codex error lines %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTheCodexErrorClassIsNeverTheErrorsText(t *testing.T) {
	for info, want := range map[string]string{
		``:                     "",
		`null`:                 "",
		`"usageLimitExceeded"`: "usage_limit_exceeded",
		`"other"`:              "other",
		`{"responseStreamDisconnected":{"httpStatusCode":null}}`: "response_stream_disconnected",
		`"` + refusalText + `"`:                                  "other",
		`"UsageLimitExceeded"`:                                   "other",
		`"` + strings.Repeat("a", 65) + `"`:                      "other",
		`{"a":1,"b":2}`:                                          "other",
		`{}`:                                                     "other",
		`42`:                                                     "other",
		`""`:                                                     "other",
	} {
		if got := codexErrorClass(json.RawMessage(info)); got != want {
			t.Errorf("codexErrorClass(%s) = %q, want %q", info, got, want)
		}
	}
}

func TestARecordRemovesOnlyRecordsPastTheirTime(t *testing.T) {
	recording(t)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	store := newTestStore(t)
	now := time.Now().UTC()
	old := now.AddDate(0, 0, -runRetentionDays-1).Format("2006-01-02")
	kept := now.AddDate(0, 0, -runRetentionDays).Format("2006-01-02")
	store.seedRun(t, runsFolder+old+"/report.md", 3)
	store.seedRun(t, runsFolder+kept+"/report.md", 4)
	store.seedRun(t, runsFolder+"notes/note.md", 5)
	store.seedRun(t, runsFolder+"notes.md", 9)
	if err := run(t.Context(), store.url, []string{"sh", "-ec", doneTurn}, nil, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	files := store.runFiles(t)
	for _, name := range []string{runsFolder + old + "/", runsFolder + old + "/report.md"} {
		if _, there := files[name]; there {
			t.Errorf("%s outlived its time", name)
		}
	}
	for _, name := range []string{runsFolder + kept + "/report.md", runsFolder + "notes/note.md", runsFolder + "notes.md"} {
		if _, there := files[name]; !there {
			t.Errorf("%s was removed", name)
		}
	}
}

// Past the records' budget a run removes the oldest days first.
func TestARecordMakesRoomByRemovingTheOldestDays(t *testing.T) {
	recording(t)
	claudeHome(t)
	budget(t, 1000)
	store := newTestStore(t)
	now := time.Now().UTC()
	oldest := now.AddDate(0, 0, -2).Format("2006-01-02")
	newer := now.AddDate(0, 0, -1).Format("2006-01-02")
	store.seedRun(t, runsFolder+oldest+"/report-000000.md", 900)
	store.seedRun(t, runsFolder+newer+"/report-000000.md", 300)
	if err := run(t.Context(), store.url, []string{"sh", "-ec", claudeTurn("success")}, nil, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	files := store.runFiles(t)
	if _, there := files[runsFolder+oldest+"/"]; there {
		t.Error("the oldest day was kept past the budget")
	}
	if _, there := files[runsFolder+newer+"/report-000000.md"]; !there {
		t.Error("a newer day was removed though the oldest made room")
	}
	if _, transcript := store.recordFile(t, runsFolder+today()+"/transcript-"); !strings.Contains(transcript, claudeSession) {
		t.Fatalf("the transcript was not saved once there was room: %q", transcript)
	}
}

// A run never removes its own day's records: without room it leaves its report.
func TestARunWithoutRoomLeavesOnlyItsReport(t *testing.T) {
	recording(t)
	claudeHome(t)
	budget(t, 1000)
	store := newTestStore(t)
	yesterday := time.Now().UTC().AddDate(0, 0, -1).Format("2006-01-02")
	store.seedRun(t, runsFolder+yesterday+"/report-000000.md", 10)
	store.seedRun(t, runsFolder+today()+"/report-earlier.md", 1000)
	if err := run(t.Context(), store.url, []string{"sh", "-ec", claudeTurn("success")}, nil, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	files := store.runFiles(t)
	if _, there := files[runsFolder+today()+"/report-earlier.md"]; !there {
		t.Fatal("the run removed its own day's records")
	}
	if _, there := files[runsFolder+yesterday+"/"]; there {
		t.Error("an older day was kept though the records were past their budget")
	}
	if len(store.recorded) != 1 {
		t.Fatalf("want only the report, got %v", store.recorded)
	}
	report := files[store.recorded[0]]
	if !strings.Contains(report, "space for records is full, so no transcript was saved.") || !strings.Contains(report, "- Transcript: none\n") {
		t.Fatalf("the report does not say the records were full:\n%s", report)
	}
}

// A listing that does not name runs/ proves nothing about the space left, so
// the run leaves its report and no transcript.
func TestAnUnreadableListingLeavesOnlyTheReport(t *testing.T) {
	recording(t)
	claudeHome(t)
	store := newTestStore(t)
	store.badListing = true
	var notice strings.Builder
	if err := run(t.Context(), store.url, []string{"sh", "-ec", claudeTurn("success")}, nil, io.Discard, &notice); err != nil {
		t.Fatal(err)
	}
	if len(store.recorded) != 1 || !strings.Contains(notice.String(), "does not name runs/") {
		t.Fatalf("recorded %v with notice %q", store.recorded, notice.String())
	}
	_, report := store.recordFile(t, runsFolder+today()+"/report-")
	if !strings.Contains(report, "could not be checked for space, so no transcript was saved.") {
		t.Fatalf("the report does not say the space was not checked:\n%s", report)
	}
}

func TestTheRedactorDropsKeyShapesAndTheRunsSecrets(t *testing.T) {
	r := newRedactor("short", "access-token-value", "access-token-value-longer", "")
	got := r.text("a access-token-value-longer b access-token-value c short " + keyShapedValue)
	if got != "a [redacted] b [redacted] c short [redacted]" {
		t.Fatalf("got %q", got)
	}
}

// A private line that holds a key is dropped whole, not only its key, and so
// is the line escaped twice, as a tool's JSON output in a transcript holds it.
func TestTheRedactorDropsAPrivateLineWholeAndTwiceEscaped(t *testing.T) {
	workspace := t.TempDir()
	line := `The key ` + keyShapedValue + ` opens the "door" & <gate>`
	writeTestFile(t, filepath.Join(workspace, "private-findings.md"), "# Private\n- "+line+"\n")
	r := newRedactor(privateLines(workspace)...)
	for _, text := range []string{line, jsonText(line), jsonText(jsonText(line))} {
		if got := r.text("a " + text + " b"); got != "a [redacted] b" {
			t.Fatalf("the private line was not dropped whole from %q: got %q", text, got)
		}
	}
}

func TestARunLeavesItsRowWhenReportUploadFails(t *testing.T) {
	recording(t)
	claudeHome(t)
	store := newTestStore(t)
	store.failReport = true

	err := run(t.Context(), store.url, []string{"sh", "-ec", claudeTurn("success")}, nil, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "save the report") {
		t.Fatalf("got %v, want the report upload error", err)
	}
	if row := store.savedRow(t); row.Outcome != "completed" || row.Harness != harnessClaude {
		t.Fatalf("unexpected run row: %+v", row)
	}
}
