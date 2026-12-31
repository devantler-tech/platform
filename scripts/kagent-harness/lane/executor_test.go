package lane

import (
	"context"
	"errors"
	"io"
	"iter"
	"log/slog"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

// journal records, in order, what the memory, the harness and the server saw.
type journal struct {
	mu      sync.Mutex
	entries []string
}

func (j *journal) add(entry string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.entries = append(j.entries, entry)
}

func (j *journal) list() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return slices.Clone(j.entries)
}

// fakeHold stands in for lane-state's session.
type fakeHold struct {
	journal   *journal
	workspace string
	gone      chan struct{}
	endErr    error
}

func (h *fakeHold) folder() string        { return h.workspace }
func (h *fakeHold) lost() <-chan struct{} { return h.gone }
func (h *fakeHold) end(save bool, refusal string) error {
	entry := "release"
	if save {
		entry = "save"
	}
	if refusal != "" {
		entry += " " + refusal
	}
	h.journal.add(entry)
	return h.endErr
}

// fakeHarness stands in for kagent's native executor: it runs one scripted turn.
type fakeHarness struct {
	journal  *journal
	turn     func(ctx context.Context, execCtx *a2asrv.ExecutorContext, yield func(a2a.Event, error) bool)
	canceled bool
	cleaned  bool
}

func (h *fakeHarness) Execute(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		h.journal.add("harness sees " + os.Getenv(memoryVariable))
		h.turn(ctx, execCtx, yield)
	}
}

func (h *fakeHarness) Cancel(context.Context, *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	h.canceled = true
	return func(func(a2a.Event, error) bool) {}
}

func (h *fakeHarness) Cleanup(context.Context, *a2asrv.ExecutorContext, a2a.SendMessageResult, error) {
	h.cleaned = true
}

func request() *a2asrv.ExecutorContext {
	return &a2asrv.ExecutorContext{TaskID: "task", ContextID: "context"}
}

func status(state a2a.TaskState) *a2a.TaskStatusUpdateEvent {
	return a2a.NewStatusUpdateEvent(request(), state, nil)
}

// scripted yields the given events in order and stops when the server does.
func scripted(events ...a2a.Event) func(context.Context, *a2asrv.ExecutorContext, func(a2a.Event, error) bool) {
	return func(_ context.Context, _ *a2asrv.ExecutorContext, yield func(a2a.Event, error) bool) {
		for _, event := range events {
			if !yield(event, nil) {
				return
			}
		}
	}
}

// laneFor wraps a harness with a fake memory that records into the same journal.
func laneFor(j *journal, h *fakeHold, harness *fakeHarness) *executor {
	return &executor{
		inner:  harness,
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		turns:  make(chan struct{}, 1),
		open: func(context.Context, string) (hold, error) {
			j.add("take")
			return h, nil
		},
	}
}

// drain runs one turn as the server does and records each event it receives.
func drain(j *journal, e a2asrv.AgentExecutor) []a2a.Event {
	var events []a2a.Event
	for event, err := range e.Execute(context.Background(), request()) {
		if err != nil {
			j.add("server gets error")
			events = append(events, nil)
			continue
		}
		if state, ok := stateOf(event); ok {
			j.add("server gets " + string(state))
		} else {
			j.add("server gets an event")
		}
		events = append(events, event)
	}
	return events
}

func newTurn(t *testing.T, turn func(context.Context, *a2asrv.ExecutorContext, func(a2a.Event, error) bool)) (*journal, *fakeHold, *fakeHarness) {
	t.Helper()
	j := &journal{}
	h := &fakeHold{journal: j, workspace: t.TempDir(), gone: make(chan struct{})}
	return j, h, &fakeHarness{journal: j, turn: turn}
}

func TestACompletedTurnSavesTheMemoryBeforeTheServerHearsOfIt(t *testing.T) {
	j, h, harness := newTurn(t, scripted(status(a2a.TaskStateWorking), status(a2a.TaskStateCompleted)))
	drain(j, laneFor(j, h, harness))
	want := []string{
		"take",
		"harness sees " + h.workspace,
		"server gets " + string(a2a.TaskStateWorking),
		"save",
		"server gets " + string(a2a.TaskStateCompleted),
	}
	if got := j.list(); !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	if folder, set := os.LookupEnv(memoryVariable); set {
		t.Fatalf("the memory folder outlived its turn: %q", folder)
	}
}

// Any turn that does not complete keeps the stored memory: the next turn starts
// from what the last completed one left.
func TestAnUnfinishedTurnReleasesTheMemoryWithoutSavingIt(t *testing.T) {
	for _, state := range []a2a.TaskState{
		a2a.TaskStateFailed, a2a.TaskStateCanceled, a2a.TaskStateRejected,
		a2a.TaskStateInputRequired, a2a.TaskStateAuthRequired,
	} {
		t.Run(string(state), func(t *testing.T) {
			ending := status(state)
			j, h, harness := newTurn(t, scripted(ending))
			events := drain(j, laneFor(j, h, harness))
			want := []string{"take", "harness sees " + h.workspace, "release", "server gets " + string(state)}
			if got := j.list(); !slices.Equal(got, want) {
				t.Fatalf("got %q, want %q", got, want)
			}
			if len(events) != 1 || events[0] != ending {
				t.Fatalf("the harness's own event did not reach the server unchanged: %v", events)
			}
		})
	}
	t.Run("error", func(t *testing.T) {
		j, h, harness := newTurn(t, func(_ context.Context, _ *a2asrv.ExecutorContext, yield func(a2a.Event, error) bool) {
			yield(nil, errors.New("model unavailable"))
		})
		drain(j, laneFor(j, h, harness))
		want := []string{"take", "harness sees " + h.workspace, "release", "server gets error"}
		if got := j.list(); !slices.Equal(got, want) {
			t.Fatalf("got %q, want %q", got, want)
		}
	})
}

// The scheduler counts a completed run as done. One whose memory is lost must
// not report it.
func TestATurnWhoseMemoryWasNotSavedDoesNotReportCompletion(t *testing.T) {
	j, h, harness := newTurn(t, scripted(status(a2a.TaskStateCompleted)))
	h.endErr = errors.New("store unavailable")
	events := drain(j, laneFor(j, h, harness))
	if len(events) != 1 {
		t.Fatalf("got %d events, want the one ending the turn", len(events))
	}
	update, ok := events[0].(*a2a.TaskStatusUpdateEvent)
	if !ok || update.Status.State != a2a.TaskStateFailed || update.Status.Message == nil ||
		update.TaskID != "task" || update.ContextID != "context" {
		t.Fatalf("got %#v, want a failed status for the same task with a reason", events[0])
	}
}

func TestATurnThatCannotTakeTheMemoryDoesNotRun(t *testing.T) {
	j, _, harness := newTurn(t, scripted(status(a2a.TaskStateCompleted)))
	e := laneFor(j, nil, harness)
	e.open = func(context.Context, string) (hold, error) { return nil, errors.New("store unreachable") }
	events := drain(j, e)
	if got, want := j.list(), []string{"server gets error"}; !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	if len(events) != 1 || events[0] != nil {
		t.Fatalf("got %v, want only the error", events)
	}
}

// lane-state ends a session whose lease it lost without being asked. The turn
// must then stop: another run may already hold the role's memory.
func TestALostLeaseStopsTheTurn(t *testing.T) {
	stopped := make(chan struct{})
	j, h, harness := newTurn(t, func(ctx context.Context, _ *a2asrv.ExecutorContext, yield func(a2a.Event, error) bool) {
		if !yield(status(a2a.TaskStateWorking), nil) {
			return
		}
		select {
		case <-ctx.Done():
			close(stopped)
			yield(status(a2a.TaskStateCanceled), nil)
		case <-time.After(10 * time.Second):
			yield(status(a2a.TaskStateCompleted), nil)
		}
	})
	h.endErr = errors.New("lane-state: exit status 1")
	e := laneFor(j, h, harness)
	done := make(chan []a2a.Event, 1)
	go func() { done <- drain(j, e) }()
	time.Sleep(50 * time.Millisecond)
	close(h.gone)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the turn kept running after its lease was lost")
	}
	events := <-done
	if state, _ := stateOf(events[len(events)-1]); state != a2a.TaskStateCanceled {
		t.Fatalf("the turn ended %s, want the harness's canceled state", state)
	}
	if got := j.list(); got[len(got)-2] != "release" {
		t.Fatalf("got %q, want the memory released, never saved", got)
	}
}

// An ordinary end of the session after the turn asked for it is no loss.
func TestAServerThatStopsListeningReleasesTheMemory(t *testing.T) {
	j, h, harness := newTurn(t, scripted(status(a2a.TaskStateWorking), status(a2a.TaskStateCompleted)))
	for range laneFor(j, h, harness).Execute(context.Background(), request()) {
		break
	}
	if got, want := j.list(), []string{"take", "harness sees " + h.workspace, "release"}; !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	if _, set := os.LookupEnv(memoryVariable); set {
		t.Fatal("the memory folder outlived its turn")
	}
}

func TestATurnThatEndsWithoutAStateReleasesTheMemory(t *testing.T) {
	j, h, harness := newTurn(t, scripted(status(a2a.TaskStateWorking)))
	drain(j, laneFor(j, h, harness))
	want := []string{"take", "harness sees " + h.workspace, "server gets " + string(a2a.TaskStateWorking), "release"}
	if got := j.list(); !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// Events after the one that ends the turn pass through, and the memory is ended once.
func TestEventsAfterTheTurnEndedPassThrough(t *testing.T) {
	artifact := &a2a.TaskArtifactUpdateEvent{TaskID: "task", ContextID: "context"}
	j, h, harness := newTurn(t, scripted(status(a2a.TaskStateInputRequired), status(a2a.TaskStateCompleted), artifact))
	events := drain(j, laneFor(j, h, harness))
	want := []string{
		"take", "harness sees " + h.workspace, "release",
		"server gets " + string(a2a.TaskStateInputRequired),
		"server gets " + string(a2a.TaskStateCompleted), "server gets an event",
	}
	if got := j.list(); !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	if events[2] != artifact {
		t.Fatal("a later event changed on its way")
	}
}

// The memory's folder is in the process environment, which every turn shares.
func TestTurnsHoldTheMemoryOneAtATime(t *testing.T) {
	j := &journal{}
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	// A failed assertion must not leave the turns waiting.
	letGo := sync.OnceFunc(func() { close(release) })
	t.Cleanup(letGo)
	harness := &fakeHarness{journal: j, turn: func(_ context.Context, _ *a2asrv.ExecutorContext, yield func(a2a.Event, error) bool) {
		entered <- struct{}{}
		<-release
		yield(status(a2a.TaskStateCompleted), nil)
	}}
	h := &fakeHold{journal: j, workspace: t.TempDir(), gone: make(chan struct{})}
	e := laneFor(j, h, harness)
	var turns sync.WaitGroup
	for range 2 {
		turns.Go(func() { drain(j, e) })
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("no turn reached the harness")
	}
	// Give a second turn the chance to take the memory too, which it must not.
	time.Sleep(50 * time.Millisecond)
	if got := j.list(); !slices.Equal(got, []string{"take", "harness sees " + h.workspace}) {
		t.Fatalf("a second turn took the memory while the first held it: %q", got)
	}
	letGo()
	turns.Wait()
	got := j.list()
	if len(got) != 8 || got[3] != "server gets "+string(a2a.TaskStateCompleted) || got[4] != "take" {
		t.Fatalf("got %q, want the second turn to start after the first ended", got)
	}
}

func TestATurnWaitingForTheMemoryStopsWithItsRequest(t *testing.T) {
	j, h, harness := newTurn(t, scripted(status(a2a.TaskStateCompleted)))
	e := laneFor(j, h, harness)
	e.turns <- struct{}{} // Another turn holds the memory.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var got error
	for _, err := range e.Execute(ctx, request()) {
		got = err
	}
	if !errors.Is(got, context.Canceled) || len(j.list()) != 0 {
		t.Fatalf("err=%v journal=%q, want the request's end and no turn", got, j.list())
	}
}

func TestCancelAndCleanupReachTheHarness(t *testing.T) {
	j, h, harness := newTurn(t, scripted())
	e := laneFor(j, h, harness)
	for range e.Cancel(context.Background(), request()) {
	}
	cleaner, ok := a2asrv.AgentExecutor(e).(a2asrv.AgentExecutionCleaner)
	if !ok {
		t.Fatal("the lane hides the harness's cleanup")
	}
	cleaner.Cleanup(context.Background(), request(), nil, nil)
	if !harness.canceled || !harness.cleaned {
		t.Fatalf("canceled=%v cleaned=%v, want both passed to the harness", harness.canceled, harness.cleaned)
	}
}

func TestAnUnboundAgentKeepsItsHarness(t *testing.T) {
	harness := &fakeHarness{journal: &journal{}}
	var role *Role
	if role.Wrap(harness, nil) != a2asrv.AgentExecutor(harness) {
		t.Fatal("an Agent without a role got a lane")
	}
	if got := role.Instruct("be helpful"); got != "be helpful" {
		t.Fatalf("an Agent without a role got instructions: %q", got)
	}
}

// creditRefusal is how ADK ends a turn the Anthropic API refused for credit: a
// failed status whose message is the model call's error.
const creditRefusal = `llm error response (code 400): "Your credit balance is too low to access the Anthropic API. Please go to Plans & Billing to upgrade or purchase credits."`

func failedWith(text string) *a2a.TaskStatusUpdateEvent {
	return a2a.NewStatusUpdateEvent(request(), a2a.TaskStateFailed,
		a2a.NewMessageForTask(a2a.MessageRoleAgent, request(), a2a.NewTextPart(text)))
}

// A turn the model provider refused releases the memory with the refusal's
// class, never its words; any other turn that did not complete releases it
// plainly, whatever its message says.
func TestARefusedTurnNamesItsRefusalWhenItReleases(t *testing.T) {
	refusedTask := &a2a.Task{ID: "task", ContextID: "context", Status: a2a.TaskStatus{State: a2a.TaskStateFailed,
		Message: a2a.NewMessageForTask(a2a.MessageRoleAgent, request(), a2a.NewTextPart(creditRefusal))}}
	for name, c := range map[string]struct {
		turn func(context.Context, *a2asrv.ExecutorContext, func(a2a.Event, error) bool)
		want string
	}{
		"credit, in a failed status": {scripted(failedWith(creditRefusal)), "release credit-or-spend-limit"},
		"credit, in a failed task":   {scripted(refusedTask), "release credit-or-spend-limit"},
		"a spend limit": {scripted(failedWith(`llm error response (code 400): "You have reached your specified API usage limits. Raise your spend limit to continue."`)),
			"release credit-or-spend-limit"},
		"credit, in an error": {func(_ context.Context, _ *a2asrv.ExecutorContext, yield func(a2a.Event, error) bool) {
			yield(nil, errors.New(creditRefusal))
		}, "release credit-or-spend-limit"},
		"an overloaded model": {scripted(failedWith(`llm error response (code 529): "Overloaded"`)), "release"},
		"no message":          {scripted(status(a2a.TaskStateFailed)), "release"},
		"a cancelled turn that mentions credit": {scripted(a2a.NewStatusUpdateEvent(request(), a2a.TaskStateCanceled,
			a2a.NewMessageForTask(a2a.MessageRoleAgent, request(), a2a.NewTextPart(creditRefusal)))), "release"},
		"a question about the spend limit": {scripted(a2a.NewStatusUpdateEvent(request(), a2a.TaskStateInputRequired,
			a2a.NewMessageForTask(a2a.MessageRoleAgent, request(), a2a.NewTextPart("Should I raise the spend limit?")))), "release"},
	} {
		t.Run(name, func(t *testing.T) {
			j, h, harness := newTurn(t, c.turn)
			drain(j, laneFor(j, h, harness))
			if got := j.list(); len(got) != 4 || got[2] != c.want {
				t.Fatalf("got %q, want the memory ended with %q", got, c.want)
			}
		})
	}
}

// A completed turn is saved, whatever its last words say.
func TestACompletedTurnNamesNoRefusal(t *testing.T) {
	completed := a2a.NewStatusUpdateEvent(request(), a2a.TaskStateCompleted,
		a2a.NewMessageForTask(a2a.MessageRoleAgent, request(), a2a.NewTextPart("Checked the credit balance is too low alert.")))
	j, h, harness := newTurn(t, scripted(completed))
	drain(j, laneFor(j, h, harness))
	if got := j.list(); len(got) != 4 || got[2] != "save" {
		t.Fatalf("got %q, want the memory saved", got)
	}
}
