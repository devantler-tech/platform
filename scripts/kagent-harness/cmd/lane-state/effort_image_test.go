package main

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// Run the image's Claude Code against a local scripted model. Inspect the
// native requests to see whether a second turn keeps the first turn's context
// and whether the effort change reaches the model request.
func TestTheImagesClaudeChangesEffortBetweenTurns(t *testing.T) {
	program := os.Getenv("LANE_TEST_PROGRAM")
	if !strings.HasSuffix(program, "claude") {
		t.Skip("only in the Claude image")
	}

	const firstAnswer = "The marker is paper kite."
	const secondPrompt = "What marker did you give me?"
	type modelCall struct {
		effort  string
		history bool
	}
	var mu sync.Mutex
	var calls []modelCall
	model := claudeModel(t, func(request claudeRequest, history string) string {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, modelCall{request.OutputConfig.Effort, strings.Contains(history, firstAnswer)})
		if strings.Contains(history, secondPrompt) && strings.Contains(history, firstAnswer) {
			return claudeSays("paper kite")
		}
		return claudeSays(firstAnswer)
	})

	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	args := append(claudeArgs(program, ""), "--effort", "low", "--tools", "")
	command := exec.CommandContext(ctx, args[0], args[1:]...)
	command.Dir = t.TempDir()
	command.Env = []string{
		"HOME=" + t.TempDir(),
		"ANTHROPIC_BASE_URL=" + model,
		"ANTHROPIC_API_KEY=none",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
	}
	command.Stderr = os.Stderr
	input, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if command.ProcessState == nil {
			_ = command.Wait()
		}
	})

	frames := bufio.NewScanner(output)
	frames.Buffer(make([]byte, 4096), 1<<20)
	messages := json.NewEncoder(input)
	first := scriptedClaudeTurn(t, messages, frames, "Give me a marker for the next turn.")
	effort := scriptedClaudeTurn(t, messages, frames, "/effort high")
	second := scriptedClaudeTurn(t, messages, frames, secondPrompt)
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	for frames.Scan() {
		var frame claudeTestResult
		if err := json.Unmarshal(frames.Bytes(), &frame); err != nil || frame.Type == "result" {
			t.Fatalf("unexpected frame after the final result: %v", err)
		}
	}
	if err := frames.Err(); err != nil {
		t.Fatal(err)
	}
	if err := command.Wait(); err != nil {
		t.Fatal(err)
	}
	if first.Session == "" || effort.Session != first.Session || second.Session != first.Session {
		t.Fatal("the two tasks and the effort command did not use the same session")
	}
	if first.Result != firstAnswer || second.Result != "paper kite" {
		t.Errorf("unexpected task results: %q, %q", first.Result, second.Result)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []modelCall{{effort: "low"}, {effort: "high", history: true}}
	if !slices.Equal(calls, want) {
		t.Errorf("model calls = %+v, want %+v", calls, want)
	}
}

type claudeTestResult struct {
	Type    string
	Subtype string
	Session string `json:"session_id"`
	Result  string
	IsError bool `json:"is_error"`
}

func scriptedClaudeTurn(t *testing.T, messages *json.Encoder, frames *bufio.Scanner, prompt string) claudeTestResult {
	t.Helper()
	request := map[string]any{
		"type": "user",
		"message": map[string]string{
			"role":    "user",
			"content": prompt,
		},
	}
	if err := messages.Encode(request); err != nil {
		t.Fatalf("send %q: %v", prompt, err)
	}
	for frames.Scan() {
		var frame claudeTestResult
		if err := json.Unmarshal(frames.Bytes(), &frame); err != nil {
			t.Fatalf("decode frame for %q: %v", prompt, err)
		}
		if frame.Type != "result" {
			continue
		}
		if frame.Subtype != "success" || frame.IsError {
			t.Fatalf("%q did not complete successfully: %s: %s", prompt, frame.Subtype, frame.Result)
		}
		return frame
	}
	t.Fatalf("no result for %q: %v", prompt, frames.Err())
	return claudeTestResult{}
}
