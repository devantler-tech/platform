package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// The image build runs this in the finished Claude image, without a network. The model
// ends its turn while a background command still runs, and Claude Code replies again when
// that ends. kagent fails a run that says anything after its end, so lane-redact passes the
// end on last, and once. It also names the tokens of all replies, which it can only do
// while it finds the end in what this version of Claude Code writes.
func TestTheImagesClaudeEndsItsRunOnce(t *testing.T) {
	program := os.Getenv("LANE_TEST_PROGRAM")
	if !strings.HasSuffix(program, "claude") {
		t.Skip("only in the Claude image")
	}
	model := claudeModel(t, func(_ claudeRequest, said string) string {
		switch {
		case strings.Contains(said, "task-notification"):
			return claudeSays("the last reply")
		case strings.Contains(said, `"tool_result"`):
			return claudeSays("the first end")
		default:
			return claudeUses("Bash", map[string]any{"command": "sleep 3", "description": "wait", "run_in_background": true})
		}
	})
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ANTHROPIC_BASE_URL", model)
	t.Setenv("ANTHROPIC_API_KEY", "none")
	t.Setenv("CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC", "1")
	args := claudeArgs(program, "")
	claude := exec.CommandContext(t.Context(), args[0], args[1:]...)
	claude.Stdin, claude.Stderr = strings.NewReader(claudePrompt), os.Stderr
	redact := exec.CommandContext(t.Context(), "lane-redact", "--stream", "", "0 0 0 0")
	var stream bytes.Buffer
	redact.Stdout, redact.Stderr = &stream, os.Stderr
	var err error
	if redact.Stdin, err = claude.StdoutPipe(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the run said:\n%s", stream.String())
		}
	})
	if err := claude.Start(); err != nil {
		t.Fatal(err)
	}
	if err := redact.Run(); err != nil {
		t.Fatal(err)
	}
	if err := claude.Wait(); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(stream.String()), "\n")
	var ends []int
	for i, line := range lines {
		var event struct {
			Type   string
			Origin struct{ Kind string }
		}
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatalf("not an event: %s", line)
		}
		if event.Type == "result" && event.Origin.Kind != "task-notification" {
			ends = append(ends, i)
		}
	}
	if len(ends) != 1 || ends[0] != len(lines)-1 {
		t.Errorf("the run ends at %v of %d events, want once and last", ends, len(lines))
	}
	if !strings.Contains(stream.String(), "the last reply") {
		t.Error("Claude Code did not reply again when its background command ended")
	}
	const used = "[lane] this turn used 3 input, 0 cached, 0 written, 6 output tokens"
	if strings.Count(stream.String(), "[lane] this turn used") != 1 || !strings.Contains(stream.String(), used) {
		t.Errorf("the run does not say once: %s", used)
	}
}
