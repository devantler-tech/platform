package lane

import (
	"context"
	"fmt"
	"iter"
	"log/slog"
	"os"
	"sync"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

// unsaved is the reason a completed turn whose memory was not saved fails.
const unsaved = "the turn completed, but the role's memory could not be saved"

// hold is one turn's hold on the role's memory.
type hold interface {
	// folder is where the memory was restored for the turn.
	folder() string
	// lost is closed when the hold ends without the turn asking: its lease is lost.
	lost() <-chan struct{}
	// end saves the memory when save is set, then releases it. A nil error is
	// the only proof that both happened.
	end(save bool) error
}

// executor runs each turn of the harness's executor with the memory held.
type executor struct {
	inner  a2asrv.AgentExecutor
	open   func(context.Context) (hold, error)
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

		held, err := e.open(ctx)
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
		finish := func(save bool) error {
			ended = true
			stopWatching()
			_ = os.Unsetenv(memoryVariable)
			return held.end(save)
		}
		defer func() {
			if !ended {
				if err := finish(false); err != nil {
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
				state, _ := stateOf(event)
				completed := err == nil && state == a2a.TaskStateCompleted
				if endErr := finish(completed); endErr != nil {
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
