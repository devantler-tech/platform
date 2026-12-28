package main

import (
	"fmt"
	"io"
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

	model := claudeModel(t, func(request claudeRequest, said string) string {
		results := strings.Count(said, `"tool_result"`)
		block := claudeSays("done")
		seen.mu.Lock()
		defer seen.mu.Unlock()
		if len(request.Messages) > 0 && strings.Contains(string(request.Messages[0].Content), "the helper's task") {
			seen.helper++
			seen.told, seen.tools = said, nil
			for _, tool := range request.Tools {
				seen.tools = append(seen.tools, tool.Name)
			}
			switch results {
			case 0:
				block = claudeUses("Write", map[string]any{"file_path": seen.outside, "content": "refused"})
			case 1:
				block = claudeUses("Write", map[string]any{"file_path": seen.inside, "content": "allowed"})
			}
		} else {
			seen.main = said
			if results == 0 {
				block = claudeUses("Agent", map[string]any{"description": "one task", "prompt": "the helper's task",
					"subagent_type": "lane-helper", "run_in_background": false})
			}
		}
		return block
	})

	t.Chdir(checkout)
	for name, value := range map[string]string{
		"HOME": home, "ANTHROPIC_BASE_URL": model, "ANTHROPIC_API_KEY": "none", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
		// What the start script sets for a run that may have helpers.
		"LANE_HELPERS": helpers, "LANE_HELPER_ROOT": root, "LANE_RUN_STARTED": fmt.Sprint(time.Now().Unix()),
	} {
		t.Setenv(name, value)
	}
	var stream strings.Builder
	_, success, err := runClaude(t.Context(), claudeArgs(program, "project"), strings.NewReader(claudePrompt), io.MultiWriter(&stream), os.Stderr, t.TempDir(), &runRecord{started: time.Now()})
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
