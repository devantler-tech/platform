// Package cascade runs one task: a cheaper model first, a stronger one once if
// the task's own checks fail. The checks decide, never a model's opinion.
package cascade

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/devantler-tech/platform/scripts/agent-engine/budget"
)

// Task is one piece of work with checks a machine can run.
type Task struct {
	ID     string `json:"id"`
	Type   string `json:"type"`
	Prompt string `json:"prompt"`
}

// Step is one lane in a workflow.
type Step struct {
	Lane  string `json:"lane"`
	Model string `json:"model"`
}

// Workflow is the reviewed choice for a task type: one step is a single run,
// two are a cascade.
type Workflow struct {
	Name  string `json:"name"`
	Steps []Step `json:"steps"`
}

// Outcome says how a task or attempt ended.
type Outcome string

// Held means nobody judged the work: the budget, the provider or the checks
// were not available. It never leads to a dearer model.
const (
	Accepted Outcome = "accepted"
	Rejected Outcome = "rejected"
	Held     Outcome = "held"
)

// Attempt is what one model did.
type Attempt struct {
	Step    Step         `json:"step"`
	Outcome Outcome      `json:"outcome"`
	Cost    budget.Micro `json:"costMicroUSD"`
	Seconds float64      `json:"seconds"`
	Detail  string       `json:"detail,omitempty"`
}

// Record is the evidence a later routing proposal is made from.
type Record struct {
	Time     time.Time    `json:"time"`
	Task     string       `json:"task"`
	Type     string       `json:"type"`
	Workflow string       `json:"workflow"`
	Outcome  Outcome      `json:"outcome"`
	Cost     budget.Micro `json:"costMicroUSD"`
	Attempts []Attempt    `json:"attempts"`
}

// Runner lets a lane's agent work on the task in its own fresh workspace and
// returns that workspace. Evidence holds the failed checks of the attempt before.
type Runner interface {
	Run(ctx context.Context, run string, step Step, task Task, evidence string) (workspace string, err error)
}

// Gate runs the task's checks on a workspace. An error means the checks could
// not run, which is neither a pass nor a failure of the work.
type Gate interface {
	Check(ctx context.Context, task Task, workspace string) (passed bool, evidence string, err error)
}

// Engine runs tasks.
type Engine struct {
	Runner Runner
	Gate   Gate
	Ledger *budget.Ledger
	Log    io.Writer
	Now    func() time.Time
}

const maxSteps = 2

// Run works through the workflow and records every attempt.
func (e *Engine) Run(ctx context.Context, task Task, flow Workflow) (Record, error) {
	if len(flow.Steps) == 0 || len(flow.Steps) > maxSteps {
		return Record{}, fmt.Errorf("workflow %s needs one or two steps", flow.Name)
	}
	started := e.Now()
	record := Record{Time: started.UTC(), Task: task.ID, Type: task.Type, Workflow: flow.Name, Outcome: Held}
	// One run name for the whole chain, so the run limit covers its retries.
	run := fmt.Sprintf("%s/%s/%d", flow.Name, task.ID, started.UnixNano())
	evidence := ""
	for _, step := range flow.Steps {
		attempt := e.attempt(ctx, run, step, task, &evidence)
		record.Attempts = append(record.Attempts, attempt)
		record.Cost += attempt.Cost
		record.Outcome = attempt.Outcome
		if attempt.Outcome != Rejected {
			break
		}
	}
	raw, err := json.Marshal(record)
	if err == nil {
		_, err = e.Log.Write(append(raw, '\n'))
	}
	if err != nil {
		return record, fmt.Errorf("record the run: %w", err)
	}
	return record, nil
}

func (e *Engine) attempt(ctx context.Context, run string, step Step, task Task, evidence *string) (a Attempt) {
	started, before := e.Now(), e.Ledger.Totals(run).Run
	a = Attempt{Step: step, Outcome: Held}
	defer func() {
		a.Cost = e.Ledger.Totals(run).Run - before
		a.Seconds = e.Now().Sub(started).Seconds()
	}()
	if err := e.Ledger.Check(); err != nil {
		a.Detail = err.Error()
		return a
	}
	workspace, err := e.Runner.Run(ctx, run, step, task, *evidence)
	if err != nil {
		a.Detail = err.Error()
		return a
	}
	passed, found, err := e.Gate.Check(ctx, task, workspace)
	switch {
	case err != nil:
		a.Detail = errors.Join(errors.New("the checks could not run"), err).Error()
	case passed:
		a.Outcome = Accepted
	default:
		a.Outcome, *evidence = Rejected, found
	}
	return a
}
