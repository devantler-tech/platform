package cascade

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/devantler-tech/platform/scripts/agent-engine/budget"
)

type fakeRunner struct {
	ledger   *budget.Ledger
	cost     map[string]budget.Micro
	fail     map[string]error
	evidence []string
}

func (f *fakeRunner) Run(_ context.Context, run string, step Step, _ Task, evidence string) (string, error) {
	f.evidence = append(f.evidence, evidence)
	if err := f.fail[step.Lane]; err != nil {
		return "", err
	}
	_, err := f.ledger.Reserve(run, step.Lane, f.cost[step.Lane])
	return step.Lane, err
}

type fakeGate struct {
	passes map[string]bool
	err    error
}

func (f fakeGate) Check(_ context.Context, _ Task, workspace string) (bool, string, error) {
	return f.passes[workspace], "failed: " + workspace, f.err
}

func TestCascade(t *testing.T) {
	flow := Workflow{Name: "cascade", Steps: []Step{{Lane: "cheap"}, {Lane: "strong"}}}
	for name, tc := range map[string]struct {
		passes   map[string]bool
		fail     map[string]error
		gateErr  error
		stop     bool
		runLimit budget.Micro
		want     Outcome
		attempts int
		cost     budget.Micro
	}{
		"cheap draft passes":        {passes: map[string]bool{"cheap": true}, runLimit: 100, want: Accepted, attempts: 1, cost: 1},
		"failed checks escalate":    {passes: map[string]bool{"strong": true}, runLimit: 100, want: Accepted, attempts: 2, cost: 11},
		"escalates only once":       {runLimit: 100, want: Rejected, attempts: 2, cost: 11},
		"provider down is held":     {passes: map[string]bool{"strong": true}, fail: map[string]error{"cheap": errors.New("down")}, runLimit: 100, want: Held, attempts: 1},
		"broken checks are held":    {passes: map[string]bool{"cheap": true}, gateErr: errors.New("no disk"), runLimit: 100, want: Held, attempts: 1, cost: 1},
		"limit covers both steps":   {passes: map[string]bool{"strong": true}, runLimit: 10, want: Held, attempts: 2, cost: 1},
		"stop switch starts nobody": {passes: map[string]bool{"cheap": true}, stop: true, runLimit: 100, want: Held, attempts: 1},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			ledger, err := budget.Open(filepath.Join(dir, "l"), filepath.Join(dir, "stop"), budget.Limits{Month: 1000, Day: 1000, Run: tc.runLimit}, time.Now)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = ledger.Close() }()
			if tc.stop {
				if err := os.WriteFile(filepath.Join(dir, "stop"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			runner := &fakeRunner{ledger: ledger, cost: map[string]budget.Micro{"cheap": 1, "strong": 10}, fail: tc.fail}
			var log bytes.Buffer
			engine := Engine{Runner: runner, Gate: fakeGate{tc.passes, tc.gateErr}, Ledger: ledger, Log: &log, Now: time.Now}
			got, err := engine.Run(context.Background(), Task{ID: "t"}, flow)
			if err != nil {
				t.Fatal(err)
			}
			if got.Outcome != tc.want || len(got.Attempts) != tc.attempts || got.Cost != tc.cost {
				t.Fatalf("got %+v", got)
			}
			if tc.stop && len(runner.evidence) != 0 {
				t.Fatal("an agent started although the switch was on")
			}
			if len(runner.evidence) == 2 && runner.evidence[1] != "failed: cheap" {
				t.Fatalf("the second model was not told what failed: %q", runner.evidence)
			}
			var stored Record
			if err := json.Unmarshal(log.Bytes(), &stored); err != nil || stored.Outcome != tc.want {
				t.Fatalf("record %q: %v", log.String(), err)
			}
		})
	}
}

func TestAWorkflowHasOneOrTwoSteps(t *testing.T) {
	for _, steps := range [][]Step{nil, make([]Step, 3)} {
		if _, err := (&Engine{}).Run(context.Background(), Task{}, Workflow{Steps: steps}); err == nil {
			t.Fatal("want an error")
		}
	}
}
