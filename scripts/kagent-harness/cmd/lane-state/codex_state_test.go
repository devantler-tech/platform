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

const emitNativeCompletion = `
IFS= read -r request
printf '%s\n' '{"jsonrpc":"2.0","id":2,"result":{"thread":{"id":"root"}}}' \
  '{"jsonrpc":"2.0","id":3,"result":{"turn":{"id":"main"}}}' \
  '{"jsonrpc":"2.0","method":"turn/completed","params":{"threadId":"child","turn":{"id":"fork","status":"completed"}}}' \
  '{"jsonrpc":"2.0","method":"turn/completed","params":{"threadId":"root","turn":{"id":"main","status":"completed"}}}'
`
const nativeStart = `{"jsonrpc":"2.0","id":3,"method":"turn/start","params":{"threadId":"root","input":[]}}` + "\n"

func TestCodexRunsInManagedCheckout(t *testing.T) {
	checkout := t.TempDir()
	recording := filepath.Join(t.TempDir(), "frames")
	t.Setenv("LANE_CODEX_CHECKOUT", checkout)
	t.Setenv("TEST_CODEX_RECORDING", recording)

	const script = `
		{ pwd -P; IFS= read -r thread; printf '%s\n' "$thread"; IFS= read -r turn; printf '%s\n' "$turn"; } >"$TEST_CODEX_RECORDING"
		printf '%s\n' '{"jsonrpc":"2.0","id":3,"result":{"turn":{"id":"main"}}}' \
		  '{"jsonrpc":"2.0","method":"turn/completed","params":{"threadId":"root","turn":{"id":"main","status":"completed"}}}'
	`
	for _, method := range []string{"thread/start", "thread/resume"} {
		t.Run(method, func(t *testing.T) {
			client := strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"` + method +
				`","params":{"cwd":"/data/workspace","model":"test-model","threadId":"root"}}` + "\n" + nativeStart)
			_, success, err := runCodex(t.Context(), []string{"sh", "-ec", script}, client, io.Discard, io.Discard, t.TempDir(), &runRecord{})
			if err != nil || !success {
				t.Fatalf("app-server test turn failed: %v", err)
			}
			data, err := os.ReadFile(recording)
			if err != nil {
				t.Fatal(err)
			}
			want, err := filepath.EvalSymlinks(checkout)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSpace(string(data)), "\n")
			if len(lines) != 3 || lines[0] != want {
				t.Fatalf("app-server started in %q, want %q", lines[0], want)
			}
			var request struct {
				Method string
				Params struct {
					Cwd      string
					Model    string
					ThreadID string
				}
			}
			if err := json.Unmarshal([]byte(lines[1]), &request); err != nil {
				t.Fatal(err)
			}
			if request.Method != method || request.Params.Cwd != checkout || request.Params.Model != "test-model" || request.Params.ThreadID != "root" {
				t.Fatalf("the app-server did not receive the managed checkout and original thread parameters: %s", lines[1])
			}
			if lines[2]+"\n" != nativeStart {
				t.Fatalf("the original turn was modified: %s", lines[2])
			}
		})
	}
}

func TestCodexBuffersRootCompletionBeforeArbitraryStartAcknowledgment(t *testing.T) {
	store := newTestStore(t)
	var output bytes.Buffer
	const script = `
		IFS= read -r request
		printf changed >"$LANE_MEMORY_DIR/cursor"
		printf '%s\n' '{"jsonrpc":"2.0","method":"turn/completed","params":{"threadId":"root","turn":{"id":"main","status":"completed"}}}' \
		  '{"jsonrpc":"2.0","id":"start-73","result":{"turn":{"id":"main"}}}'
	`
	client := strings.NewReader(`{"jsonrpc":"2.0","id":"start-73","method":"turn/start","params":{"threadId":"root","input":[]}}` + "\n")
	args := []string{"--codex-stdio", "sh", "-ec", script}
	if err := run(t.Context(), store.url, args, client, &output, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := strings.Split(strings.TrimSpace(output.String()), "\n"); len(got) != 3 ||
		!strings.Contains(got[0], `"id":"start-73"`) || !strings.Contains(got[1], "[lane] this turn ran at") || !strings.Contains(got[2], `"status":"completed"`) {
		t.Fatalf("the terminal frame did not follow its acknowledgment: %q", output.String())
	}
	if store.writes != 1 || store.releases != 1 {
		t.Fatalf("got %d writes and %d releases, want 1 of each", store.writes, store.releases)
	}
}

func TestCodexUsesSharedStateAcrossProcesses(t *testing.T) {
	store := newTestStore(t)
	for _, script := range []string{
		`test ! -e "$LANE_MEMORY_DIR/cursor"; printf first >"$LANE_MEMORY_DIR/cursor"`,
		`test "$(cat "$LANE_MEMORY_DIR/cursor")" = first; printf second >"$LANE_MEMORY_DIR/cursor"`,
		`test "$(cat "$LANE_MEMORY_DIR/cursor")" = second`,
	} {
		var output bytes.Buffer
		args := []string{"--codex-stdio", "sh", "-ec", script + "\n" + emitNativeCompletion}
		if err := run(t.Context(), store.url, args, strings.NewReader(nativeStart), &output, io.Discard); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(output.String(), `"threadId":"root","turn":{"id":"main","status":"completed"}`) {
			t.Fatal("native terminal success was lost")
		}
	}
	if store.writes != 2 || store.releases != 3 {
		t.Fatalf("got %d writes and %d releases, want 2 writes and 3 releases", store.writes, store.releases)
	}
}

func TestCodexStateWriteFailureWithholdsOnlyRootCompletion(t *testing.T) {
	store := newTestStore(t)
	store.failWrite = true
	var output bytes.Buffer
	args := []string{"--codex-stdio", "sh", "-ec", `printf change >"$LANE_MEMORY_DIR/cursor"` + "\n" + emitNativeCompletion}
	err := run(t.Context(), store.url, args, strings.NewReader(nativeStart), &output, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "save state") {
		t.Fatalf("got %v, want the save failure", err)
	}
	if strings.Contains(output.String(), `"threadId":"root","turn":{"id":"main","status":"completed"}`) ||
		!strings.Contains(output.String(), `"threadId":"child","turn":{"id":"fork","status":"completed"}`) {
		t.Fatalf("state failure mishandled the parent or child frame: %q", output.String())
	}
	if store.releases != 0 || !store.endless {
		t.Fatal("state failure did not preserve the save fence")
	}
}

func TestCodexNamesTheModelsOfATurn(t *testing.T) {
	const (
		child     = "019a0000-0000-7000-8000-0000000000aa"
		opened    = `{"jsonrpc":"2.0","id":2,"result":{"thread":{"id":"root"},"model":"model-a","reasoningEffort":"xhigh"}}`
		rerouted  = `{"jsonrpc":"2.0","method":"model/rerouted","params":{"threadId":"root","turnId":"main","fromModel":"model-a","toModel":"model-b","reason":"highRiskCyberActivity"}}`
		spawned   = `{"jsonrpc":"2.0","method":"item/completed","params":{"threadId":"root","turnId":"main","item":{"type":"subAgentActivity","id":"i","agentThreadId":"` + child + `"}}}`
		called    = `{"jsonrpc":"2.0","method":"item/completed","params":{"threadId":"root","turnId":"main","item":{"type":"collabAgentToolCall","id":"i","receiverThreadIds":["` + child + `"]}}}`
		worked    = `{"jsonrpc":"2.0","method":"turn/completed","params":{"threadId":"` + child + `","turn":{"id":"fork","status":"completed"}}}`
		talk      = `{"jsonrpc":"2.0","method":"item/completed","params":{"threadId":"root","turnId":"main","item":{"type":"agentMessage","id":"i","text":"done"}}}`
		noModel   = `{"jsonrpc":"2.0","id":2,"result":{"thread":{"id":"root"}}}`
		counted   = `{"jsonrpc":"2.0","method":"thread/tokenUsage/updated","params":{"threadId":"root","turnId":"main","tokenUsage":{"total":{"inputTokens":10},"last":{"inputTokens":10,"cachedInputTokens":6,"outputTokens":2}}}}`
		limited   = `{"jsonrpc":"2.0","method":"account/rateLimits/updated","params":{"rateLimits":{"primary":{"usedPercent":12.5,"windowDurationMins":10080,"resetsAt":1799021457}}}}`
		oddModel  = `{"jsonrpc":"2.0","id":2,"result":{"thread":{"id":"root"},"model":"two words"}}`
		started   = `{"jsonrpc":"2.0","id":3,"result":{"turn":{"id":"main"}}}`
		completed = `{"jsonrpc":"2.0","method":"turn/completed","params":{"threadId":"root","turn":{"id":"main","status":"completed"}}}`
		refused   = `{"jsonrpc":"2.0","method":"turn/completed","params":{"threadId":"root","turn":{"id":"main","status":"failed","error":{"codexErrorInfo":"usageLimitExceeded"}}}}`
		rollout   = `{"type":"session_meta","payload":{"model":"model-x"}}` + "\n" + `{"type":"turn_context","payload":{"model":"model-c","effort":"low"}}` + "\n" + `{"type":"event_msg","payload":"text"}` + "\n"
	)
	for name, tc := range map[string]struct {
		frames  []string
		rollout string
		last    string
		want    string
	}{
		"the model of the thread":  {[]string{opened, started, talk}, "", completed, "[lane] this turn was served by model-a\n[lane] this turn ran at xhigh effort"},
		"named once":               {[]string{opened, opened, started}, "", completed, "[lane] this turn was served by model-a\n[lane] this turn ran at xhigh effort"},
		"another one answered":     {[]string{opened, started, rerouted, rerouted}, "", completed, "[lane] this turn was served by model-a, model-b\n[lane] this turn ran at xhigh effort"},
		"a subagent's":             {[]string{opened, started, worked}, rollout, completed, "[lane] this turn was served by model-a, model-c\n[lane] this turn ran at xhigh, low effort"},
		"a subagent only named":    {[]string{opened, started, spawned}, rollout, completed, "[lane] this turn was served by model-a, model-c\n[lane] this turn ran at xhigh, low effort"},
		"a subagent of a call":     {[]string{opened, started, called}, rollout, completed, "[lane] this turn was served by model-a, model-c\n[lane] this turn ran at xhigh, low effort"},
		"a broken rollout":         {[]string{opened, started, worked}, rollout + "{\"type\":", completed, "[lane] this turn was served by model-a, a model of a subagent that was not found\n[lane] this turn ran at xhigh, unknown effort"},
		"an odd name in a rollout": {[]string{opened, started, worked}, rollout + `{"type":"turn_context","payload":{"model":"two words"}}`, completed, "[lane] this turn was served by model-a, a model of a subagent that was not found\n[lane] this turn ran at xhigh, unknown effort"},
		"a subagent without one":   {[]string{opened, started, worked}, "", completed, "[lane] this turn was served by model-a, a model of a subagent that was not found\n[lane] this turn ran at xhigh, unknown effort"},
		"its tokens":               {[]string{opened, started, counted}, "", completed, "[lane] this turn was served by model-a\n[lane] this turn ran at xhigh effort\n[lane] this turn used 4 input, 6 cached, 0 written, 2 output tokens"},
		"its plan's week":          {[]string{opened, started, counted, limited}, "", completed, "[lane] this turn was served by model-a\n[lane] this turn ran at xhigh effort\n[lane] the plan's week is 12.5% used and ends 2027-01-04T00:10:57Z\n[lane] this turn used 4 input, 6 cached, 0 written, 2 output tokens"},
		"a subagent's are missing": {[]string{opened, started, counted, worked}, rollout, completed, "[lane] this turn was served by model-a, model-c\n[lane] this turn ran at xhigh, low effort"},
		"none named":               {[]string{noModel, started, talk}, "", completed, "[lane] this turn ran at xhigh effort"},
		"only the subagent's":      {[]string{noModel, started, worked}, "", completed, "[lane] this turn ran at xhigh, unknown effort"},
		"no model name":            {[]string{oddModel, started}, "", completed, "[lane] this turn ran at xhigh effort"},
		"a turn that was refused":  {[]string{opened, started}, "", refused, ""},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("CODEX_HOME", home)
			t.Setenv("LANE_CODEX_CHECKOUT", "")
			writeTestFile(t, filepath.Join(home, "sessions", "2026", "12", "26", "rollout-2026-12-26T00-00-00-root.jsonl"),
				`{"type":"turn_context","payload":{"turn_id":"before","model":"model-a","effort":"max"}}`+"\n"+
					`{"type":"turn_context","payload":{"turn_id":"main","model":"model-a","effort":"xhigh"}}`+"\n")
			if tc.rollout != "" {
				writeTestFile(t, filepath.Join(home, "sessions", "2026", "12", "26", "rollout-2026-12-26T01-00-00-"+child+".jsonl"), tc.rollout)
			}
			stream := filepath.Join(home, "stream")
			writeTestFile(t, stream, strings.Join(append(tc.frames, tc.last), "\n")+"\n")
			var output bytes.Buffer
			record := &runRecord{}
			terminal, success, err := runCodex(t.Context(), []string{"sh", "-ec", `IFS= read -r request; cat "$1"`, "sh", stream},
				strings.NewReader(nativeStart), &output, io.Discard, t.TempDir(), record)
			if err != nil || success != (tc.last == completed) {
				t.Fatalf("the turn went wrong: %v", err)
			}
			if strings.Contains(output.String(), "[lane]") || strings.Contains(record.Final, "[lane]") {
				t.Fatal("the note went out before the completion, or into the record")
			}
			lines := strings.Split(strings.TrimSuffix(string(terminal), "\n"), "\n")
			if lines[len(lines)-1] != tc.last {
				t.Fatalf("the completion is not the last frame: %q", lines)
			}
			if tc.want == "" {
				if len(lines) != 1 {
					t.Fatalf("a note on a turn that was refused: %q", lines)
				}
				return
			}
			var note struct {
				Method string
				Params struct{ ThreadID, TurnID, ItemID, Delta string }
			}
			if len(lines) != 2 || json.Unmarshal([]byte(lines[0]), &note) != nil {
				t.Fatalf("want one note before the completion: %q", lines)
			}
			if p := note.Params; note.Method != "item/agentMessage/delta" || p.ThreadID != "root" || p.TurnID != "main" || p.ItemID == "" ||
				p.Delta != "\n"+tc.want+"\n" {
				t.Fatalf("got %+v", note)
			}
		})
	}
}

// kagent's driver ends a run on a question it does not know, so a question
// whether a command may run gets its refusal here and never reaches the driver.
func TestAQuestionWhetherACommandMayRunIsRefused(t *testing.T) {
	store := newTestStore(t)
	answers := filepath.Join(t.TempDir(), "answers")
	t.Setenv("TEST_CODEX_ANSWERS", answers)
	script := `
		IFS= read -r start
		for question in \
			'"id":"a","method":"item/commandExecution/requestApproval"' \
			'"id":7,"method":"item/fileChange/requestApproval"'
		do
			printf '%s\n' '{"jsonrpc":"2.0",'"$question"',"params":{"threadId":"root","turnId":"main","itemId":"call"}}'
			IFS= read -r answer
			printf '%s\n' "$answer" >>"$TEST_CODEX_ANSWERS"
		done
		printf '%s\n' '{"jsonrpc":"2.0","id":8,"method":"mcpServer/elicitation/request","params":{"threadId":"root"}}'
	` + strings.Replace(emitNativeCompletion, "IFS= read -r request\n", "", 1)
	var output strings.Builder
	args := []string{"--codex-stdio", "sh", "-ec", script}
	// The driver keeps its side open until the turn has ended.
	stdin, driver := io.Pipe()
	t.Cleanup(func() { _ = driver.Close() })
	go func() { _, _ = io.WriteString(driver, nativeStart) }()
	if err := run(t.Context(), store.url, args, stdin, &output, io.Discard); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(answers)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"jsonrpc":"2.0","id":"a","result":{"decision":"decline"}}` + "\n" + `{"jsonrpc":"2.0","id":7,"result":{"decision":"decline"}}` + "\n"
	if string(got) != want {
		t.Errorf("answered %q, want %q", got, want)
	}
	if strings.Contains(output.String(), "requestApproval") {
		t.Error("the driver got a question it ends the run on")
	}
	// The driver knows how to answer this one.
	if !strings.Contains(output.String(), "mcpServer/elicitation/request") || !strings.Contains(output.String(), "turn/completed") {
		t.Errorf("the driver did not get the rest: %s", output.String())
	}
}
