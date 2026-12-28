package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// The image build runs this in the finished Claude image, without a network, against
// a model that asks for what a helper may not do. It proves that Claude Code loads the
// image's lane-helper-guard and obeys it: a refused call has no effect and the model is
// told why, while the same helper's allowed change goes through.
func TestTheImagesClaudeObeysTheHelperGuard(t *testing.T) {
	program := os.Getenv("LANE_TEST_PROGRAM")
	if !strings.HasSuffix(program, "claude") {
		t.Skip("only in the Claude image")
	}
	t.Run("without helpers none starts", func(t *testing.T) {
		seen := helperTurn(t, program, "0")
		if seen.helper != 0 || !strings.Contains(seen.main, "this lane has no helpers that write code") {
			t.Fatalf("the helper was asked %d times, and the run was told: %s", seen.helper, seen.main)
		}
	})
	t.Run("a helper changes its own folder only", func(t *testing.T) {
		seen := helperTurn(t, program, "1")
		if !strings.Contains(seen.told, "a helper may only change files in its own work folder") {
			t.Errorf("the helper was not told of the refusal: %s", seen.told)
		}
		if _, err := os.Stat(seen.outside); !os.IsNotExist(err) {
			t.Errorf("the refused change was made: %v", err)
		}
		if data, err := os.ReadFile(seen.inside); err != nil || string(data) != "allowed" {
			t.Errorf("the allowed change was not made: %q, %v", data, err)
		}
		for _, tool := range seen.tools {
			switch tool {
			case "Read", "Grep", "Glob", "Edit", "Write":
			default:
				t.Errorf("the helper is offered %s", tool)
			}
		}
	})
}

type helperTurnResult struct {
	mu              sync.Mutex
	helper          int // how often the helper's model was asked
	main, told      string
	tools           []string
	outside, inside string
}

// helperTurn runs one turn in which the main agent starts a lane-helper. The helper
// first writes outside its folder and then inside it.
func helperTurn(t *testing.T, program, helpers string) *helperTurnResult {
	t.Helper()
	home, checkout := t.TempDir(), t.TempDir()
	root := filepath.Join(checkout, "helpers")
	seen := &helperTurnResult{outside: filepath.Join(checkout, "outside.txt"), inside: filepath.Join(root, "task", "inside.txt")}
	writeTestFile(t, filepath.Join(root, "task", ".git"), "gitdir: elsewhere\n")
	writeTestFile(t, filepath.Join(root, "task.until"), fmt.Sprint(time.Now().Add(time.Hour).Unix()))
	writeTestFile(t, filepath.Join(checkout, ".claude", "agents", "lane-helper.md"),
		"---\nname: lane-helper\ndescription: Works on one task.\ntools: Read, Grep, Glob, Edit, Write\nmodel: inherit\n---\n\nYou help.\n")

	use := func(name string, input map[string]any) string {
		data, _ := json.Marshal(input)
		partial, _ := json.Marshal(string(data))
		return fmt.Sprintf(`{"type":"tool_use","id":"toolu_%d","name":%q,"input":{}}|{"type":"input_json_delta","partial_json":%s}`, time.Now().UnixNano(), name, partial)
	}
	say := func(text string) string {
		return fmt.Sprintf(`{"type":"text","text":""}|{"type":"text_delta","text":%q}`, text)
	}
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/messages") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var request struct {
			Messages []struct{ Content json.RawMessage }
			Tools    []struct{ Name string }
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		said := ""
		for _, message := range request.Messages {
			said += string(message.Content) + "\n"
		}
		results := strings.Count(said, `"tool_result"`)
		block := say("done")
		seen.mu.Lock()
		if len(request.Messages) > 0 && strings.Contains(string(request.Messages[0].Content), "the helper's task") {
			seen.helper++
			seen.told, seen.tools = said, nil
			for _, tool := range request.Tools {
				seen.tools = append(seen.tools, tool.Name)
			}
			switch results {
			case 0:
				block = use("Write", map[string]any{"file_path": seen.outside, "content": "refused"})
			case 1:
				block = use("Write", map[string]any{"file_path": seen.inside, "content": "allowed"})
			}
		} else {
			seen.main = said
			if results == 0 {
				block = use("Agent", map[string]any{"description": "one task", "prompt": "the helper's task",
					"subagent_type": "lane-helper", "run_in_background": false})
			}
		}
		seen.mu.Unlock()
		start, delta, _ := strings.Cut(block, "|")
		reason := "end_turn"
		if strings.Contains(start, "tool_use") {
			reason = "tool_use"
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []string{
			fmt.Sprintf(`{"type":"message_start","message":{"id":"m%d","type":"message","role":"assistant","model":"claude-opus-5-6","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":1}}}`, time.Now().UnixNano()),
			`{"type":"content_block_start","index":0,"content_block":` + start + `}`,
			`{"type":"content_block_delta","index":0,"delta":` + delta + `}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"` + reason + `","stop_sequence":null},"usage":{"output_tokens":2}}`,
			`{"type":"message_stop"}`,
		} {
			var kind struct{ Type string }
			_ = json.Unmarshal([]byte(event), &kind)
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind.Type, event)
		}
	}))
	t.Cleanup(model.Close)

	t.Chdir(checkout)
	for name, value := range map[string]string{
		"HOME": home, "ANTHROPIC_BASE_URL": model.URL, "ANTHROPIC_API_KEY": "none", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
		// What the start script sets for a run that may have helpers.
		"LANE_HELPERS": helpers, "LANE_HELPER_ROOT": root, "LANE_RUN_STARTED": fmt.Sprint(time.Now().Unix()),
	} {
		t.Setenv(name, value)
	}
	args := []string{program, "-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
		"--model", "claude-opus-5-6", "--strict-mcp-config", "--dangerously-skip-permissions", "--setting-sources", "project"}
	prompt := strings.NewReader(`{"type":"user","message":{"role":"user","content":"hello"}}` + "\n")
	var stream strings.Builder
	_, success, err := runClaude(t.Context(), args, prompt, io.MultiWriter(&stream), os.Stderr, t.TempDir(), &runRecord{started: time.Now()})
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("Claude Code said:\n%s", stream.String())
		}
	})
	if err != nil || !success {
		t.Fatalf("the turn did not complete: success=%t, %v", success, err)
	}
	return seen
}
