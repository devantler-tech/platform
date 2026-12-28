package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"time"
)

// Each run also leaves one short row in its role's store, as
// runs/rows/<UTC date>-<HHMMSS>.json. A role's records are removed after a time,
// its rows never are, so runs can be compared over months (devantler-tech/platform#8764).
// Every run has a file of its own: runs that end together need no lock, and a
// broken write costs one row. A row holds names and figures, never text a run
// wrote, so nothing has to be taken out of it.
const (
	rowsFolder = runsFolder + "rows/"
	rowSchema  = "lane-run/v1"
	// The row is a small file and is saved after the report.
	rowTime = 10 * time.Second
)

// runTokens are the tokens of a run and its subagents. The input read from and
// written to the provider's cache is counted apart from the rest of the input.
type runTokens struct {
	Input   int64 `json:"input"`
	Cached  int64 `json:"cached"`
	Written int64 `json:"written"`
	Output  int64 `json:"output"`
}

// runRow is the row. What a run does not know is left out, never guessed.
type runRow struct {
	Schema  string `json:"schema"`
	Agent   string `json:"agent"`
	Harness string `json:"harness"`
	// Models are every model the run and its subagents used.
	Models []string `json:"models,omitempty"`
	// Efforts are the reasoning levels it ran at.
	Efforts []string   `json:"efforts,omitempty"`
	Started time.Time  `json:"started"`
	Seconds int64      `json:"seconds"`
	Outcome string     `json:"outcome"`
	Tokens  *runTokens `json:"tokens,omitempty"`
	// Paced is a run that ended before any work, to spare the week's allowance.
	Paced bool `json:"paced,omitempty"`
}

func (r *runRecord) row() runRow {
	agent, err := compiledAgentID(os.Getenv("OTEL_RESOURCE_ATTRIBUTES"))
	if err != nil {
		agent = "unknown"
	}
	return runRow{
		Schema:  rowSchema,
		Agent:   agent,
		Harness: r.Harness,
		Models:  r.models,
		Efforts: r.efforts,
		Started: r.started.Truncate(time.Second),
		Seconds: int64(r.ended.Sub(r.started).Seconds()),
		Outcome: r.outcome,
		Tokens:  r.tokens,
		Paced:   r.paced,
	}
}

// saveRow adds the run's row to its role's store.
func (s *stateStore) saveRow(ctx context.Context, record *runRecord) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rowTime)
	defer cancel()
	row, err := json.Marshal(record.row())
	if err != nil {
		return err
	}
	if err := s.makeFolder(ctx, rowsFolder); err != nil {
		return fmt.Errorf("make %s: %w", rowsFolder, err)
	}
	target := rowsFolder + record.started.Format("2006-01-02-150405") + ".json"
	return s.put(ctx, target, bytes.NewReader(append(row, '\n')), "application/json")
}

var claudeModelName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@\[\]-]{0,127}$`)

// claudeUsage reads the models and tokens of the whole run, subagents included,
// from Claude Code's terminal result. Claude Code counts a session from its
// start, so a resumed one would claim its earlier turns' tokens: it names its
// models alone. A part of the figures would mislead, so it is all of them or none.
func claudeUsage(record *runRecord, terminal []byte, resumed bool) {
	if level := os.Getenv("CLAUDE_CODE_EFFORT_LEVEL"); effortName.MatchString(level) {
		record.efforts = []string{level}
	}
	var result struct {
		Models map[string]struct {
			Input   *int64 `json:"inputTokens"`
			Cached  *int64 `json:"cacheReadInputTokens"`
			Written *int64 `json:"cacheCreationInputTokens"`
			Output  *int64 `json:"outputTokens"`
		} `json:"modelUsage"`
	}
	if json.Unmarshal(bytes.TrimSpace(terminal), &result) != nil || len(result.Models) == 0 {
		return
	}
	var sum runTokens
	whole := !resumed
	for _, name := range slices.Sorted(maps.Keys(result.Models)) {
		if !claudeModelName.MatchString(name) {
			name = "unknown"
		}
		record.models = append(record.models, name)
	}
	for _, used := range result.Models {
		if used.Input == nil || used.Cached == nil || used.Written == nil || used.Output == nil ||
			min(*used.Input, *used.Cached, *used.Written, *used.Output) < 0 {
			whole = false
			break
		}
		sum.Input += *used.Input
		sum.Cached += *used.Cached
		sum.Written += *used.Written
		sum.Output += *used.Output
	}
	if whole {
		record.tokens = &sum
	}
}
