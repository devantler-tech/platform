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
	if got := strings.Split(strings.TrimSpace(output.String()), "\n"); len(got) != 2 ||
		!strings.Contains(got[0], `"id":"start-73"`) || !strings.Contains(got[1], `"status":"completed"`) {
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
		opened    = `{"jsonrpc":"2.0","id":2,"result":{"thread":{"id":"root"},"model":"model-a"}}`
		rerouted  = `{"jsonrpc":"2.0","method":"model/rerouted","params":{"threadId":"root","turnId":"main","fromModel":"model-a","toModel":"model-b","reason":"highRiskCyberActivity"}}`
		spawned   = `{"jsonrpc":"2.0","method":"item/started","params":{"threadId":"root","turnId":"main","item":{"type":"collabAgentToolCall","id":"i","model":"model-c"}}}`
		talk      = `{"jsonrpc":"2.0","method":"item/completed","params":{"threadId":"root","turnId":"main","item":{"type":"agentMessage","id":"i","text":"done","model":"model-d"}}}`
		noModel   = `{"jsonrpc":"2.0","id":2,"result":{"thread":{"id":"root"}}}`
		oddModel  = `{"jsonrpc":"2.0","id":2,"result":{"thread":{"id":"root"},"model":"two\\nlines"}}`
		started   = `{"jsonrpc":"2.0","id":3,"result":{"turn":{"id":"main"}}}`
		completed = `{"jsonrpc":"2.0","method":"turn/completed","params":{"threadId":"root","turn":{"id":"main","status":"completed"}}}`
	)
	for name, tc := range map[string]struct {
		frames []string
		want   string
	}{
		"the model of the thread": {[]string{opened, started, talk}, "model-a"},
		"named once":              {[]string{opened, opened, started}, "model-a"},
		"another one answered":    {[]string{opened, started, rerouted, rerouted}, "model-a, model-b"},
		"a subagent's":            {[]string{opened, started, spawned}, "model-a, model-c"},
		"none named":              {[]string{noModel, started, talk}, ""},
		"no model name":           {[]string{oddModel, started}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			var output bytes.Buffer
			record := &runRecord{}
			in := strings.NewReader(strings.Join(append(tc.frames, completed), "\n") + "\n")
			terminal, success, err := readCodex(in, &output, &codexInvocation{threadID: "root", startID: "3"}, func() {}, record)
			if err != nil || !success {
				t.Fatalf("the turn failed: %v", err)
			}
			if strings.Contains(output.String(), "[lane]") || strings.Contains(record.Final, "[lane]") {
				t.Fatal("the note went out before the completion, or into the record")
			}
			lines := strings.Split(strings.TrimSuffix(string(terminal), "\n"), "\n")
			if lines[len(lines)-1] != completed {
				t.Fatalf("the completion is not the last frame: %q", lines)
			}
			if tc.want == "" {
				if len(lines) != 1 {
					t.Fatalf("a note without a model: %q", lines)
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
				p.Delta != "\n[lane] this turn was served by "+tc.want+"\n" {
				t.Fatalf("got %+v", note)
			}
		})
	}
}
