package lane

import (
	"context"
	"fmt"
	"iter"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"sync"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

// unsaved is the reason a completed turn fails when lane-state could not save
// the role's memory or the run's report.
const unsaved = "the turn completed, but the role's memory or the run's report could not be saved"

// hold is one turn's hold on the role's memory.
type hold interface {
	// folder is where the memory was restored for the turn.
	folder() string
	// lost is closed when the hold ends without the turn asking: its lease is lost.
	lost() <-chan struct{}
	// end saves the memory when save is set, then releases it, naming the
	// class of the provider's refusal that ended the turn, if one did. A nil
	// error is the only proof that both happened.
	end(save bool, refusal string) error
}

// refusals are the model provider's refusals a turn can end with, known by the
// provider's words in the error that ended it. They are the schedule Job's
// classes for the same words (agent-schedules in the platform's services), so a
// run's report and the scheduler's log name a refusal alike. Only the class
// leaves the harness, never the words.
var refusals = []struct {
	class string
	words *regexp.Regexp
}{
	{"credit-or-spend-limit", regexp.MustCompile(`(?i)credit balance is too low|spend limit|spending limit`)},
}

// refusalOf is the class of the provider's refusal that ended a turn, or ""
// when the turn ended any other way. ADK ends a turn the model call failed
// with a failed status whose message is the call's error. Any other ending's
// message is the model's own text, such as a question for the user, so only an
// error or a failed status can name a refusal.
func refusalOf(event a2a.Event, err error) string {
	var text strings.Builder
	if err != nil {
		text.WriteString(err.Error())
	}
	var status *a2a.TaskStatus
	switch event := event.(type) {
	case *a2a.TaskStatusUpdateEvent:
		status = &event.Status
	case *a2a.Task:
		status = &event.Status
	}
	if status != nil && status.State == a2a.TaskStateFailed && status.Message != nil {
		for _, part := range status.Message.Parts {
			text.WriteString("\n" + part.Text())
		}
	}
	for _, refusal := range refusals {
		if refusal.words.MatchString(text.String()) {
			return refusal.class
		}
	}
	return ""
}

// executor runs each turn of the harness's executor with the memory held.
type executor struct {
	inner  a2asrv.AgentExecutor
	open   func(ctx context.Context, session string) (hold, error)
	logger *slog.Logger
	// turns admits one turn at a time: the memory's folder is in the process
	// environment, which every turn's tools inherit.
	turns chan struct{}
}

var (
	_ a2asrv.AgentExecutor         = (*executor)(nil)
	_ a2asrv.AgentExecutionCleaner = (*executor)(nil)
)

func (e *executor) Execute(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		select {
		case e.turns <- struct{}{}:
		case <-ctx.Done():
			yield(nil, ctx.Err())
			return
		}
		defer func() { <-e.turns }()
		// A reply that arrived outside a turn belongs to no turn's note.
		takeServed()

		held, err := e.open(ctx, execCtx.ContextID)
		if err != nil {
			yield(nil, fmt.Errorf("take the role's memory: %w", err))
			return
		}
		turnCtx, stopTurn := context.WithCancel(ctx)
		defer stopTurn()

		// Another run may take the memory once the lease is lost, so the turn stops.
		watching := make(chan struct{})
		stopWatching := sync.OnceFunc(func() { close(watching) })
		go func() {
			select {
			case <-held.lost():
				e.logger.ErrorContext(ctx, "the role's memory was lost during the turn; stopping it", "task_id", execCtx.TaskID)
				stopTurn()
			case <-watching:
			}
		}()
		ended := false
		finish := func(save bool, refusal string) error {
			ended = true
			stopWatching()
			_ = os.Unsetenv(memoryVariable)
			return held.end(save, refusal)
		}
		defer func() {
			if !ended {
				if err := finish(false, ""); err != nil {
					e.logger.ErrorContext(ctx, "release the role's memory", "task_id", execCtx.TaskID, "error", err)
				}
			}
		}()
		if err := os.Setenv(memoryVariable, held.folder()); err != nil {
			yield(nil, fmt.Errorf("hand the role's memory to the turn: %w", err))
			return
		}

		for event, err := range e.inner.Execute(turnCtx, execCtx) {
			// kagent may suspend the sandbox as soon as it has the event that ends
			// the turn, so the memory is saved or released before it is passed on.
			if !ended && endsTurn(event, err) {
				// The transcript names the models that served the turn, ahead of
				// the event that ends it.
				if note := servedNote(takeServed()); note != "" {
					if !yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateWorking,
						a2a.NewMessageForTask(a2a.MessageRoleAgent, execCtx, a2a.NewTextPart(note))), nil) {
						return
					}
				}
				state, _ := stateOf(event)
				completed := err == nil && state == a2a.TaskStateCompleted
				refusal := ""
				if !completed {
					refusal = refusalOf(event, err)
				}
				if endErr := finish(completed, refusal); endErr != nil {
					e.logger.ErrorContext(ctx, "end the turn's hold on the role's memory",
						"task_id", execCtx.TaskID, "saved", completed, "error", endErr)
					if completed {
						event = a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateFailed,
							a2a.NewMessageForTask(a2a.MessageRoleAgent, execCtx, a2a.NewTextPart(unsaved)))
					}
				}
			}
			if !yield(event, err) {
				return
			}
		}
	}
}

// Cancel leaves the stop to the harness. The stopped turn's own end releases
// the memory.
func (e *executor) Cancel(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return e.inner.Cancel(ctx, execCtx)
}

// Cleanup keeps the harness's own cleanup after an execution.
func (e *executor) Cleanup(ctx context.Context, execCtx *a2asrv.ExecutorContext, result a2a.SendMessageResult, err error) {
	if cleaner, ok := e.inner.(a2asrv.AgentExecutionCleaner); ok {
		cleaner.Cleanup(ctx, execCtx, result, err)
	}
}

func stateOf(event a2a.Event) (a2a.TaskState, bool) {
	switch event := event.(type) {
	case *a2a.TaskStatusUpdateEvent:
		return event.Status.State, true
	case *a2a.Task:
		return event.Status.State, true
	}
	return "", false
}

// endsTurn matches kagent's own test: an error, a terminal state, or a wait for
// the user, after each of which the turn's process may be suspended.
func endsTurn(event a2a.Event, err error) bool {
	if err != nil {
		return true
	}
	state, ok := stateOf(event)
	return ok && (state.Terminal() || state == a2a.TaskStateInputRequired || state == a2a.TaskStateAuthRequired)
}
