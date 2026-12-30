package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type claudeRequest struct {
	Messages     []struct{ Content json.RawMessage }
	Tools        []struct{ Name string }
	OutputConfig struct{ Effort string } `json:"output_config"`
}

const claudePrompt = `{"type":"user","message":{"role":"user","content":"hello"}}` + "\n"

// claudeArgs is how kagent's driver starts Claude Code for one turn.
func claudeArgs(program, sources string) []string {
	return []string{program, "-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose", "--include-partial-messages",
		"--model", "claude-opus-5-6", "--strict-mcp-config", "--dangerously-skip-permissions", "--setting-sources", sources}
}

// claudeSays and claudeUses are one content block, as its start and its only delta.
func claudeSays(text string) string {
	return fmt.Sprintf(`{"type":"text","text":""}|{"type":"text_delta","text":%q}`, text)
}

func claudeUses(name string, input map[string]any) string {
	data, _ := json.Marshal(input)
	partial, _ := json.Marshal(string(data))
	return fmt.Sprintf(`{"type":"tool_use","id":"toolu_%d","name":%q,"input":{}}|{"type":"input_json_delta","partial_json":%s}`, time.Now().UnixNano(), name, partial)
}

// claudeModel serves a model for the image's Claude Code. Every call it answers uses one
// input and two output tokens. It returns the model's address.
func claudeModel(t *testing.T, answer func(request claudeRequest, said string) string) string {
	t.Helper()
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/messages") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var request claudeRequest
		_ = json.NewDecoder(r.Body).Decode(&request)
		said := ""
		for _, message := range request.Messages {
			said += string(message.Content) + "\n"
		}
		start, delta, _ := strings.Cut(answer(request, said), "|")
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
	return model.URL
}
