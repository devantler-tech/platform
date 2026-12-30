package main

import (
	"encoding/json"
	"fmt"
	"slices"
)

// codexCounts are the tokens of one model call, or of several. Codex counts the
// input read from and written to the provider's cache as part of the input.
type codexCounts struct {
	InputTokens, CachedInputTokens, CacheWriteInputTokens, OutputTokens int64
}

type codexTurnKey struct{ thread, turn string }

// codexTokens adds up the calls of the threads of one app-server process. Codex
// reports a thread's total, which spans its earlier turns, and its last call: the
// calls are what belongs to this turn, as kagent counts them too.
type codexTokens struct {
	used map[codexTurnKey]codexCounts
	seen map[string]codexCounts
}

func (t *codexTokens) read(params json.RawMessage) {
	var update struct {
		ThreadID, TurnID string
		TokenUsage       struct{ Total, Last codexCounts }
	}
	if json.Unmarshal(params, &update) != nil || update.ThreadID == "" {
		return
	}
	// Codex repeats a report when something else about the thread changed.
	total, last := update.TokenUsage.Total, update.TokenUsage.Last
	if total == (codexCounts{}) || t.seen[update.ThreadID] == total {
		return
	}
	if t.used == nil {
		t.used, t.seen = map[codexTurnKey]codexCounts{}, map[string]codexCounts{}
	}
	t.seen[update.ThreadID] = total
	key := codexTurnKey{update.ThreadID, update.TurnID}
	sum := t.used[key]
	sum.InputTokens += last.InputTokens
	sum.CachedInputTokens += last.CachedInputTokens
	sum.CacheWriteInputTokens += last.CacheWriteInputTokens
	sum.OutputTokens += last.OutputTokens
	t.used[key] = sum
}

// sum is the tokens of a turn and its subagents, or nil when the root or a
// subagent reported none: a sum with a part missing would make a turn look
// cheaper than it was. A resumed root thread reports its earlier turn first, which
// is left out.
func (t *codexTokens) sum(root, turn string, children []string) *runTokens {
	var sum codexCounts
	counted := map[string]bool{}
	for key, used := range t.used {
		if key.thread == root && key.turn != turn {
			continue
		}
		counted[key.thread] = true
		sum.InputTokens += used.InputTokens
		sum.CachedInputTokens += used.CachedInputTokens
		sum.CacheWriteInputTokens += used.CacheWriteInputTokens
		sum.OutputTokens += used.OutputTokens
	}
	if !counted[root] || slices.ContainsFunc(children, func(child string) bool { return !counted[child] }) {
		return nil
	}
	input := sum.InputTokens - sum.CachedInputTokens - sum.CacheWriteInputTokens
	if min(input, sum.CachedInputTokens, sum.CacheWriteInputTokens, sum.OutputTokens) < 0 {
		return nil
	}
	return &runTokens{Input: input, Cached: sum.CachedInputTokens, Written: sum.CacheWriteInputTokens, Output: sum.OutputTokens}
}

// line is the transcript's line on the tokens of a turn, or "" when they are not
// known.
func (t *runTokens) line() string {
	if t == nil {
		return ""
	}
	return fmt.Sprintf("[lane] this turn used %d input, %d cached, %d written, %d output tokens",
		t.Input, t.Cached, t.Written, t.Output)
}
