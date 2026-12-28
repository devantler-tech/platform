package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// The image build runs this in the finished Codex image, without a network, for
// each model of the OpenAI Agents. Codex runs a model it does not know on general
// settings, and says so only in its log. The test also proves what depends on the
// model's own entry: it runs a command, gets no subagents and asks for the fast tier.
// Codex refuses a forced rm, tells the model, and the turn goes on.
func TestTheImagesCodexKnowsTheModel(t *testing.T) {
	program, name := os.Getenv("LANE_TEST_PROGRAM"), os.Getenv("LANE_TEST_MODEL")
	if program == "" || name == "" {
		t.Skip("only in the Codex image")
	}
	kept := t.TempDir()
	var mu sync.Mutex
	var asked []string
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/responses") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		asked = append(asked, string(body))
		turn := len(asked)
		mu.Unlock()
		item := `{"type":"message","role":"assistant","id":"m","content":[{"type":"output_text","text":"done"}]}`
		command := map[int]string{1: "rm -rf -- " + kept, 2: "echo ran-$((40+2))"}[turn]
		if command != "" {
			arguments, _ := json.Marshal(map[string]string{"cmd": command})
			item = fmt.Sprintf(`{"type":"function_call","id":"c%d","call_id":"call%d","name":"exec_command","arguments":%q}`, turn, turn, arguments)
			// A model in code mode calls its tools from a script.
			if strings.Contains(string(body), `"type":"custom","name":"exec"`) {
				script := fmt.Sprintf("text(JSON.stringify(await tools.exec_command(%s)))", arguments)
				item = fmt.Sprintf(`{"type":"custom_tool_call","id":"c%d","call_id":"call%d","name":"exec","input":%q}`, turn, turn, script)
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []string{
			`{"type":"response.created","response":{"id":"r"}}`,
			`{"type":"response.output_item.done","item":` + item + `}`,
			`{"type":"response.completed","response":{"id":"r","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`,
		} {
			var kind struct{ Type string }
			_ = json.Unmarshal([]byte(event), &kind)
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind.Type, event)
		}
	}))
	t.Cleanup(model.Close)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("LANE_CODEX_CHECKOUT", t.TempDir())
	record := &runRecord{started: time.Now(), fast: true}
	var stream strings.Builder
	// As kagent's driver starts it, in a run that is far enough behind its pace.
	args := []string{program, "app-server", "--strict-config", "--stdio"}
	success, err := imageCodexTurn(t, args, model.URL, name, "", &stream, record)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("Codex said:\n%s", stream.String())
		}
	})
	if err != nil || !success || record.Final != "done" {
		t.Fatalf("the turn did not complete: success=%t, %v, the last message is %q", success, err, record.Final)
	}
	if strings.Contains(stream.String(), "Model metadata for") {
		t.Errorf("this Codex does not know %s and falls back to general settings", name)
	}
	if !strings.Contains(stream.String(), `"aggregatedOutput":"ran-42\n"`) {
		t.Error("the model's command did not run")
	}
	if _, err := os.Stat(kept); err != nil {
		t.Errorf("the forced rm ran: %v", err)
	}
	if !slices.Contains(record.Facts, "Commands and edits Codex asked about, all refused: 1") {
		t.Errorf("the report does not say that a command was refused: %q", record.Facts)
	}
	if len(asked) != 3 {
		t.Errorf("the model was asked %d times, want 3", len(asked))
	}
	for _, body := range asked {
		var request struct {
			ServiceTier string `json:"service_tier"`
			Reasoning   struct{ Effort string }
		}
		if err := json.Unmarshal([]byte(body), &request); err != nil || request.ServiceTier != "priority" || request.Reasoning.Effort != "xhigh" {
			t.Errorf("the model was asked at tier %q and effort %q (%v)", request.ServiceTier, request.Reasoning.Effort, err)
		}
		if strings.Contains(body, "spawn_agent") {
			t.Error("the model is offered subagents")
		}
	}
	path, problems := codexRollout(filepath.Join(os.Getenv("CODEX_HOME"), "sessions"), record.Session)
	if path == "" {
		t.Fatalf("the run's transcript was not found: %v", problems)
	}
	if turns := rolloutTurns(path); len(turns) != 1 || turns[0].Model != name || turns[0].Effort != "xhigh" {
		t.Errorf("the transcript names the turns %+v", turns)
	}
}
