package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestOnlyANumberUpToThreeAllowsHelpers(t *testing.T) {
	for setting, want := range map[string]int{"": 0, "0": 0, "1": 1, "3": 3, "4": 0, "-1": 0, "two": 0} {
		if got := helpersAllowed(setting); got != want {
			t.Errorf("%q allows %d helpers, want %d", setting, got, want)
		}
	}
	if arguments := helperArguments(0); arguments != nil {
		t.Errorf("a run without helpers gets %q", arguments)
	}
	if arguments := helperArguments(2); !slices.Contains(arguments, "agents.max_concurrent_threads_per_session=2") {
		t.Errorf("a run with two helpers gets %q", arguments)
	}
}

func TestTheGuardKnowsWhatAHelperMayDo(t *testing.T) {
	now := time.Now()
	for _, test := range []struct {
		agent, tool, command string
		age                  time.Duration
		refused              string
	}{
		{tool: "collaborationspawn_agent", age: time.Hour},
		{tool: "collaborationspawn_agent", age: helpersTime, refused: "over three hours"},
		{tool: "collaborationfollowup_task", age: helpersTime, refused: "over three hours"},
		{tool: "spawn_agent", age: helpersTime, refused: "over three hours"},
		{tool: "collaborationwait_agent", age: helpersTime},
		{tool: "Bash", command: "gh pr create --draft", age: helpersTime},
		{agent: "a", tool: "collaborationspawn_agent", refused: "starts no helpers"},
		{agent: "a", tool: "collaborationfollowup_task", refused: "starts no helpers"},
		{agent: "a", tool: "collaborationsend_message"},
		{agent: "a", tool: "Bash", command: "go test ./..."},
		{agent: "a", tool: "Bash", command: "rg -n curl scripts && git log --oneline -5"},
		{agent: "a", tool: "Bash", command: "git diff push.go; git -C /data/workspace/w status"},
		{agent: "a", tool: "Bash", command: "cat docs/gh-notes.md"},
		{agent: "a", tool: "Bash", command: "gh pr merge 1", refused: "does not reach GitHub"},
		{agent: "a", tool: "Bash", command: "cd x && GH_PAGER= /usr/bin/gh api user", refused: "does not reach GitHub"},
		{agent: "a", tool: "Bash", command: "for i in 1 2; do timeout 5 curl -s http://x; done", refused: "does not reach GitHub"},
		{agent: "a", tool: "Bash", command: "echo $(wget -qO- http://x)", refused: "does not reach GitHub"},
		{agent: "a", tool: "Bash", command: "bash .claude/scripts/agent-claim.sh acquire 1", refused: "does not reach GitHub"},
		{agent: "a", tool: "Bash", command: "git -C w -c a=b push origin x", refused: "does not reach GitHub"},
		{agent: "a", tool: "Bash", command: "cat /memory/MEMORY.md", refused: "memory is the Engineer's"},
		{agent: "a", tool: "Bash", command: `echo x >>"$LANE_MEMORY_DIR/MEMORY.md"`, refused: "memory is the Engineer's"},
		{agent: "a", tool: "apply_patch", command: "*** Update File: /memory/MEMORY.md", refused: "memory is the Engineer's"},
		{agent: "a", tool: "apply_patch", command: "*** Update File: a.sh\n+gh pr view"},
		{tool: "apply_patch", command: "*** Update File: /memory/MEMORY.md"},
	} {
		question := toolQuestion{AgentID: test.agent, Tool: test.tool}
		question.Input.Command = test.command
		got := refuseHelper(question, "/memory", now.Add(-test.age), now)
		if (test.refused == "") != (got == "") || !strings.Contains(got, test.refused) {
			t.Errorf("%q %s %q after %s: %q, want %q", test.agent, test.tool, test.command, test.age, got, test.refused)
		}
	}
}

// Codex lets a call through when the hook fails in any other way than this one.
func TestTheGuardRefusesWhatItCannotJudge(t *testing.T) {
	started := fmt.Sprint(time.Now().Unix())
	for _, test := range []struct {
		name, started, input, refused string
	}{
		{"a helper's test", started, `{"agent_id":"a","tool_name":"Bash","tool_input":{"command":"make test"}}`, ""},
		{"a helper's merge", started, `{"agent_id":"a","tool_name":"Bash","tool_input":{"command":"gh pr merge 1"}}`, "does not reach GitHub"},
		{"a tool with other input", started, `{"tool_name":"mcp__x","tool_input":[1]}`, ""},
		{"a tool whose command is a list", started, `{"tool_name":"mcp__x","tool_input":{"command":["ls"]}}`, ""},
		{"no question", started, "", "could not be read"},
		{"no start", "", `{"tool_name":"Bash"}`, "start of the run"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(helpersStartedVariable, test.started)
			err := guardHelper(strings.NewReader(test.input))
			if (err == nil) != (test.refused == "") || err != nil && !strings.Contains(err.Error(), test.refused) {
				t.Errorf("the guard said %v, want %q", err, test.refused)
			}
		})
	}
}

// Only a run with helpers pays for a question before every tool call.
func TestOnlyARunWithHelpersIsGuarded(t *testing.T) {
	for setting, want := range map[string]bool{"": false, "2": true} {
		t.Setenv(helpersVariable, setting)
		if got := strings.Contains(requirements(), "--helper-guard"); got != want {
			t.Errorf("%s=%q: guarded=%t, want %t", helpersVariable, setting, got, want)
		}
	}
}
