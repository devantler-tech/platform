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
	"sync/atomic"
	"testing"
	"time"
)

// The image build runs this in each finished image, without a network, against
// a model that only counts. It proves that the Claude Code and the Codex in the image ask
// their stop hook and go on in the same conversation, which a new version of
// either could change.
func TestTheImagesProgramIsSentBack(t *testing.T) {
	program := os.Getenv("LANE_TEST_PROGRAM")
	if program == "" {
		t.Skip("only in an image")
	}
	claude := strings.HasSuffix(program, "claude")
	var asked, told atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if path := r.URL.Path; !strings.HasSuffix(path, "/messages") && !strings.HasSuffix(path, "/responses") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "end the run yet") {
			told.Add(1)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		text := fmt.Sprintf("answer %d", asked.Add(1))
		events := []string{
			`{"type":"response.created","response":{"id":"r"}}`,
			`{"type":"response.output_item.done","item":{"type":"message","role":"assistant","id":"i","content":[{"type":"output_text","text":"` + text + `"}]}}`,
			`{"type":"response.completed","response":{"id":"r","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`,
		}
		if claude {
			events = []string{
				`{"type":"message_start","message":{"id":"` + text + `","type":"message","role":"assistant","model":"claude-opus-5-6","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":1}}}`,
				`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"` + text + `"}}`,
				`{"type":"content_block_stop","index":0}`,
				`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":2}}`,
				`{"type":"message_stop"}`,
			}
		}
		for _, event := range events {
			var kind struct{ Type string }
			_ = json.Unmarshal([]byte(event), &kind)
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind.Type, event)
		}
	}))
	t.Cleanup(model.Close)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("LANE_CODEX_CHECKOUT", readyCheckout(t, readyList))
	t.Setenv(sendBackVariable, "2")
	record := &runRecord{started: time.Now()}
	turn := imageCodex
	if claude {
		turn = imageClaude
	}
	var stream strings.Builder
	success, err := turn(t, program, model.URL, &stream, record)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the program said:\n%s", stream.String())
		}
	})
	if err != nil || !success {
		t.Fatalf("the turn did not complete: success=%t, %v", success, err)
	}
	facts := strings.Join(record.Facts, "\n")
	if asked.Load() != 2 || told.Load() != 1 || record.Final != "answer 2" ||
		!strings.Contains(facts, "Sent back to work: 1 of at most 2 times; the run ended because it changed nothing") {
		t.Fatalf("the model was asked %d times and told %d times, the last message is %q, and the report says %q", asked.Load(), told.Load(), record.Final, facts)
	}
}

func imageClaude(t *testing.T, program, model string, stream io.Writer, record *runRecord) (bool, error) {
	t.Setenv("ANTHROPIC_BASE_URL", model)
	t.Setenv("ANTHROPIC_API_KEY", "none")
	t.Setenv("CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC", "1")
	settings := filepath.Join(os.Getenv("HOME"), "settings.json")
	if err := writeNew(settings, []byte(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"/usr/local/bin/lane-state --stop-hook","timeout":120}]}]}}`)); err != nil {
		t.Fatal(err)
	}
	args := []string{program, "-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
		"--model", "claude-opus-5-6", "--strict-mcp-config", "--setting-sources", "project", "--settings", settings}
	prompt := strings.NewReader(`{"type":"user","message":{"role":"user","content":"hello"}}` + "\n")
	_, success, err := runClaude(t.Context(), args, prompt, stream, os.Stderr, t.TempDir(), record)
	return success, err
}

func imageCodex(t *testing.T, program, model string, stream io.Writer, record *runRecord) (bool, error) {
	return imageCodexTurn(t, []string{program, "app-server"}, model, "gpt-5.5", "", stream, record)
}

// kagentPolicy is the approval policy kagent's driver starts every thread with.
const kagentPolicy = `{"granular":{"sandbox_approval":false,"rules":false,"skill_approval":false,"request_permissions":false,"mcp_elicitations":true}}`

// imageCodexTurn runs one turn of name with the image's Codex, whose provider is the server at model.
func imageCodexTurn(t *testing.T, args []string, model, name, signIn string, stream io.Writer, record *runRecord) (bool, error) {
	folder := filepath.Join(os.Getenv("HOME"), ".codex")
	if err := os.Mkdir(folder, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", folder)
	t.Setenv("MODEL_KEY", "none")
	provider := fmt.Sprintf("env_key = \"MODEL_KEY\"\nbase_url = %q", model+"/v1")
	if signIn != "" {
		if err := writeNew(filepath.Join(folder, "auth.json"), []byte(signIn)); err != nil {
			t.Fatal(err)
		}
		provider = fmt.Sprintf("requires_openai_auth = true\nbase_url = %q", model+"/v1")
	}
	requirements := strings.Replace(signInRequirements, "requires_openai_auth = true", provider, 1)
	// The image's link in /etc/codex names this file. The other tests use another.
	if err := writeNew("/tmp/codex-requirements.toml", []byte(requirements)); err != nil {
		t.Fatal(err)
	}
	requests, driver := io.Pipe()
	replies, stdout := io.Pipe()
	go func() {
		_, _ = io.WriteString(driver, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"test","version":"1"},"capabilities":{"experimentalApi":true}}}`+"\n")
		for frames := json.NewDecoder(replies); ; {
			var reply struct {
				ID     json.Number
				Result struct{ Thread struct{ ID string } }
				Error  json.RawMessage
			}
			if frames.Decode(&reply) != nil {
				return
			}
			if reply.Error != nil {
				t.Logf("Codex refused request %s: %s", reply.ID, reply.Error)
			}
			switch reply.ID {
			case "1":
				_, _ = io.WriteString(driver, `{"jsonrpc":"2.0","method":"initialized","params":{}}
{"jsonrpc":"2.0","id":2,"method":"thread/start","params":{"cwd":"/tmp","approvalPolicy":`+kagentPolicy+`,"sandbox":"danger-full-access","model":"`+name+`","modelProvider":"kagent-openai"}}
`)
			case "2":
				_, _ = fmt.Fprintf(driver, `{"jsonrpc":"2.0","id":3,"method":"turn/start","params":{"threadId":%q,"input":[{"type":"text","text":"hello"}]}}`+"\n", reply.Result.Thread.ID)
			}
		}
	}()
	_, success, err := runCodex(t.Context(), args, requests, io.MultiWriter(stdout, stream), os.Stderr, t.TempDir(), record)
	_ = stdout.Close()
	return success, err
}
