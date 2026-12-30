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

// The image build runs this in the finished Codex image, without a network, for each
// model of the OpenAI Agents. The model starts a helper, and the helper asks for what
// it may not do. It proves that Codex turns helpers on from the command line, gives
// each side its rules, and asks the guard about a helper's calls and obeys it.
func TestTheImagesCodexObeysTheHelperGuard(t *testing.T) {
	program, name := os.Getenv("LANE_TEST_PROGRAM"), os.Getenv("LANE_TEST_MODEL")
	if program == "" || name == "" {
		t.Skip("only in the Codex image")
	}
	made := t.TempDir()
	touch := func(file string) string { return "touch " + filepath.Join(made, file) }
	spawn := codexCall{"collaboration", "spawn_agent", `{"task_name":"one","message":"go","fork_turns":"none"}`}
	turns := map[string][]codexCall{
		"run":    {spawn, {"collaboration", "wait_agent", `{"timeout_ms":60000}`}, shellCall("gh --version; " + touch("run"))},
		"helper": {shellCall("gh pr merge 1; " + touch("merged")), shellCall(`echo x >"$LANE_MEMORY_DIR/x"; ` + touch("remembered")), spawn, shellCall(touch("helper"))},
	}
	var mu sync.Mutex
	asked := map[string][]string{}
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/responses") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		body, _ := io.ReadAll(r.Body)
		who := "run"
		if strings.Contains(string(body), "You are a helper of the devantler-tech portfolio") {
			who = "helper"
		}
		mu.Lock()
		asked[who] = append(asked[who], string(body))
		turn := len(asked[who])
		mu.Unlock()
		item := `{"type":"message","role":"assistant","id":"m","content":[{"type":"output_text","text":"` + who + ` done"}]}`
		if turn <= len(turns[who]) {
			item = turns[who][turn-1].item(fmt.Sprintf("%s%d", who, turn), string(body))
		}
		answerCodex(w, item)
	}))
	t.Cleanup(model.Close)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("LANE_CODEX_CHECKOUT", t.TempDir())
	t.Setenv(helpersVariable, "2")
	record := &runRecord{started: time.Now()}
	var stream strings.Builder
	success, err := imageCodexTurn(t, []string{program, "app-server", "--strict-config", "--stdio"}, model.URL, name, "", &stream, record)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("Codex said:\n%s", stream.String())
		}
	})
	if err != nil || !success || record.Final != "run done" {
		t.Fatalf("the turn did not complete: success=%t, %v, the last message is %q", success, err, record.Final)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(record.Children) != 1 || len(asked["helper"]) != len(turns["helper"])+1 {
		t.Fatalf("the run had the helpers %q, and the helper's model was asked %d times", record.Children, len(asked["helper"]))
	}
	for file, want := range map[string]bool{"run": true, "helper": true, "merged": false, "remembered": false} {
		if _, err := os.Stat(filepath.Join(made, file)); (err == nil) != want {
			t.Errorf("the command for %s ran: %t, want %t", file, err == nil, want)
		}
	}
	told := asked["helper"][len(asked["helper"])-1]
	for _, reason := range []string{"a helper does not reach GitHub", "the role's memory is the Engineer's", "a helper starts no helpers"} {
		if !strings.Contains(told, reason) {
			t.Errorf("the helper was not told that %s", reason)
		}
	}
	if !strings.Contains(asked["run"][0], "This lane has helpers: up to 2 sub-agents") {
		t.Error("the run was not told when to use helpers")
	}
	if strings.Contains(asked["run"][0], "Do not spawn sub-agents unless") {
		t.Error("the run is still told to use none")
	}
}

// codexCall is one tool call of the test's model.
type codexCall struct{ group, tool, arguments string }

func shellCall(command string) codexCall {
	arguments, _ := json.Marshal(map[string]string{"cmd": command})
	return codexCall{"", "exec_command", string(arguments)}
}

func (c codexCall) item(id, request string) string {
	// A model in code mode calls its tools from a script, but not the helpers' tools.
	if c.group == "" && strings.Contains(request, `"type":"custom","name":"exec"`) {
		return fmt.Sprintf(`{"type":"custom_tool_call","id":"c%s","call_id":%q,"name":"exec","input":%q}`, id, id,
			fmt.Sprintf("text(JSON.stringify(await tools.%s(%s)))", c.tool, c.arguments))
	}
	group := ""
	if c.group != "" {
		group = fmt.Sprintf(`"namespace":%q,`, c.group)
	}
	return fmt.Sprintf(`{"type":"function_call","id":"c%s","call_id":%q,%s"name":%q,"arguments":%q}`, id, id, group, c.tool, c.arguments)
}

// answerCodex sends one item as the model's whole answer.
func answerCodex(w http.ResponseWriter, item string) {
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
}
