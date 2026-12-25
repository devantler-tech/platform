// Package trial proves the engine end to end without a real model: scripted
// providers speak the two native protocols behind the real meter, their answers
// are written into real Go modules, and `go test` is the gate.
//
// The pass rates are scripted, so the numbers show that the mechanism and its
// accounting work. They say nothing about how good a model is.
package trial

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devantler-tech/platform/scripts/agent-engine/budget"
	"github.com/devantler-tech/platform/scripts/agent-engine/cascade"
	"github.com/devantler-tech/platform/scripts/agent-engine/meter"
)

type job struct {
	id, broken, fixed, check string
	cheapSolves              bool
}

// Each task is a small bug with a test that fails before the fix.
var jobs = []job{
	{"sum", "func F(a, b int) int { return a - b }", "func F(a, b int) int { return a + b }", "F(2, 3) == 5", true},
	{"max", "func F(a, b int) int { return min(a, b) }", "func F(a, b int) int { return max(a, b) }", "F(2, 3) == 3", true},
	{"even", "func F(a, b int) bool { return a%2 == 1 }", "func F(a, b int) bool { return a%2 == 0 }", "F(-3, 0) == false && F(4, 0)", true},
	{"clamp", "func F(a, b int) int { return a }", "func F(a, b int) int { return min(a, b) }", "F(9, 3) == 3 && F(1, 3) == 1", true},
	{"abs", "func F(a, b int) int { return a - b }", "func F(a, b int) int { return max(a-b, b-a) }", "F(2, 5) == 3 && F(5, 2) == 3", false},
	{"ceil", "func F(a, b int) int { return a / b }", "func F(a, b int) int { return (a + b - 1) / b }", "F(7, 2) == 4 && F(6, 2) == 3", false},
}

const (
	cheap, strong = "openai", "anthropic"
	inputTokens   = 20000
	outputTokens  = 4000
)

// provider answers with the scripted patch in the lane's own protocol.
func provider(calls *atomic.Int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Input    string `json:"input"`
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(raw, &body)
		asked := body.Input
		if len(body.Messages) > 0 {
			asked = body.Messages[0].Content
		}
		var answer string
		for _, j := range jobs {
			if strings.HasPrefix(asked, j.id+"\n") {
				answer = j.fixed
				if r.URL.Path == "/v1/responses" && !j.cheapSolves {
					answer = j.broken
				}
			}
		}
		text, _ := json.Marshal(answer)
		if r.URL.Path == "/v1/responses" {
			_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.output_text.done\",\"text\":%s}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":%d,\"output_tokens\":%d}}}\n\n", text, inputTokens, outputTokens)
			return
		}
		_, _ = fmt.Fprintf(w, "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":%d,\"output_tokens\":1}}}\n\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"text\":%s}}\n\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":%d}}\n\n", inputTokens, text, outputTokens)
	})
}

// agent is the smallest possible harness: one call, whose answer is the fix.
type agent struct {
	meter *meter.Meter
	url   string
	dir   string
	runs  int
}

func (a *agent) Run(ctx context.Context, run string, step cascade.Step, task cascade.Task, evidence string) (string, error) {
	done, err := a.meter.OpenRun(step.Lane, run)
	if err != nil {
		return "", err
	}
	defer done()
	prompt := task.ID + "\n" + task.Prompt + "\n" + evidence + strings.Repeat(" context", 5000)
	path, body := "responses", map[string]any{"model": step.Model, "input": prompt}
	if step.Lane == strong {
		path, body = "messages", map[string]any{"model": step.Model, "max_tokens": 8000, "messages": []map[string]string{{"role": "user", "content": prompt}}}
	}
	raw, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.url+"/lanes/"+step.Lane+"/v1/"+path, bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	stream, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, bytes.TrimSpace(stream))
	}
	fix := ""
	for line := range strings.Lines(string(stream)) {
		var event struct {
			Text  string `json:"text"`
			Delta struct {
				Text string `json:"text"`
			} `json:"delta"`
		}
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event) == nil {
			fix += event.Text + event.Delta.Text
		}
	}
	a.runs++
	workspace := filepath.Join(a.dir, fmt.Sprint(a.runs))
	return workspace, write(workspace, map[string]string{"go.mod": "module task\n\ngo 1.27\n", "f.go": "package task\n\n" + fix + "\n"})
}

func write(dir string, files map[string]string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// goTest adds the task's test after the agent is done, so no agent can edit it.
type goTest struct{}

func (goTest) Check(ctx context.Context, task cascade.Task, workspace string) (bool, string, error) {
	for _, j := range jobs {
		if j.id != task.ID {
			continue
		}
		test := "package task\n\nimport \"testing\"\n\nfunc TestF(t *testing.T) {\n\tif !(" + j.check + ") {\n\t\tt.Fatal(\"want " + j.check + "\")\n\t}\n}\n"
		if err := write(workspace, map[string]string{"f_test.go": test}); err != nil {
			return false, "", err
		}
		cmd := exec.CommandContext(ctx, "go", "test", "-vet=off", "./...")
		cmd.Dir = workspace
		cmd.Env = append(os.Environ(), "GOFLAGS=-mod=mod", "GOWORK=off")
		out, err := cmd.CombinedOutput()
		var failed *exec.ExitError
		if err == nil || errors.As(err, &failed) {
			return err == nil, string(out), ctx.Err()
		}
		return false, "", err
	}
	return false, "", errors.New("unknown task")
}

type result struct {
	accepted, rejected, held, escalated int
	cost                                budget.Micro
	providerCalls                       int64
	detail                              string
}

func run(t *testing.T, flow cascade.Workflow, limits budget.Limits) result {
	t.Helper()
	calls := &atomic.Int64{}
	upstream := httptest.NewServer(provider(calls))
	defer upstream.Close()
	dir := t.TempDir()
	ledger, err := budget.Open(filepath.Join(dir, "ledger"), filepath.Join(dir, "stop"), limits, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ledger.Close() }()
	// List prices read on 2026-12-25 for GPT-6 Luna and Claude Opus 5.6.
	m, err := meter.New(ledger, map[string]meter.Lane{
		cheap:  {Protocol: meter.Responses, Upstream: upstream.URL, Model: "gpt-6-luna", MaxOutput: 8000, Price: meter.Price{Input: 0.1, CacheWrite: 0.1, CacheRead: 0.01, Output: 0.5}},
		strong: {Protocol: meter.Messages, Upstream: upstream.URL, Model: "claude-opus-5-6", MaxOutput: 8000, Price: meter.Price{Input: 4, CacheWrite: 8, CacheRead: 0.2, Output: 20}},
	}, http.DefaultTransport)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(m)
	defer server.Close()
	engine := cascade.Engine{Runner: &agent{meter: m, url: server.URL, dir: dir}, Gate: goTest{}, Ledger: ledger, Log: io.Discard, Now: time.Now}
	var r result
	for _, j := range jobs {
		record, err := engine.Run(context.Background(), cascade.Task{ID: j.id, Type: "bounded-fix", Prompt: j.broken}, flow)
		if err != nil {
			t.Fatal(err)
		}
		r.cost += record.Cost
		if len(record.Attempts) > 1 {
			r.escalated++
		}
		switch record.Outcome {
		case cascade.Accepted:
			r.accepted++
		case cascade.Rejected:
			r.rejected++
		case cascade.Held:
			r.held++
			r.detail = record.Attempts[len(record.Attempts)-1].Detail
		}
	}
	r.providerCalls = calls.Load()
	return r
}

var (
	cheapStep  = cascade.Step{Lane: cheap, Model: "gpt-6-luna"}
	strongStep = cascade.Step{Lane: strong, Model: "claude-opus-5-6"}
	plenty     = budget.Limits{Month: budget.USD(40), Day: budget.USD(5), Run: budget.USD(3)}
)

func report(t *testing.T, name string, r result) {
	each := "none accepted"
	if r.accepted > 0 {
		each = (r.cost / budget.Micro(r.accepted)).String()
	}
	t.Logf("%-14s accepted %d, rejected %d, held %d, escalated %d, provider calls %d, cost %s, per accepted task %s %s",
		name, r.accepted, r.rejected, r.held, r.escalated, r.providerCalls, r.cost, each, r.detail)
}

func TestTheCascadeMatchesTheStrongModelForLess(t *testing.T) {
	t.Parallel()
	var single, weak, both result
	t.Run("workflows", func(t *testing.T) {
		for _, arm := range []struct {
			flow cascade.Workflow
			out  *result
		}{
			{cascade.Workflow{Name: "strong-only", Steps: []cascade.Step{strongStep}}, &single},
			{cascade.Workflow{Name: "cheap-only", Steps: []cascade.Step{cheapStep}}, &weak},
			{cascade.Workflow{Name: "cascade", Steps: []cascade.Step{cheapStep, strongStep}}, &both},
		} {
			t.Run(arm.flow.Name, func(t *testing.T) {
				t.Parallel()
				*arm.out = run(t, arm.flow, plenty)
			})
		}
	})
	report(t, "strong only", single)
	report(t, "cheap only", weak)
	report(t, "cascade", both)
	if single.accepted != 6 || weak.accepted != 4 || weak.rejected != 2 || both.accepted != 6 || both.escalated != 2 {
		t.Fatal("the gate or the cascade decided wrongly")
	}
	if both.cost >= single.cost {
		t.Fatal("the cascade should cost less")
	}
}

func TestTheBudgetStopsTheWork(t *testing.T) {
	t.Parallel()
	limits := plenty
	limits.Day = budget.USD(0.9)
	r := run(t, cascade.Workflow{Name: "strong-only", Steps: []cascade.Step{strongStep}}, limits)
	report(t, "small budget", r)
	if r.held == 0 || r.accepted == 0 || r.cost > limits.Day || r.providerCalls != int64(r.accepted) {
		t.Fatal("the limit did not stop the work before the provider")
	}
	if !strings.Contains(r.detail, "day limit") {
		t.Fatalf("stopped for another reason: %s", r.detail)
	}
}
