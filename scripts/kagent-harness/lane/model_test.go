package lane

import (
	"context"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

func TestModelSettings(t *testing.T) {
	for _, test := range []struct {
		name, effort, fallback string
		refused                bool
	}{
		{name: "unset"},
		{name: "both", effort: "medium", fallback: "claude-opus-5-5"},
		{name: "effort alone", effort: "xhigh"},
		{name: "fallback alone", fallback: "claude-opus-5-5"},
		{name: "another case", effort: "Medium", refused: true},
		{name: "not an effort", effort: "medium ", refused: true},
		{name: "another provider", fallback: "gpt-6", refused: true},
		{name: "more than a name", fallback: "claude-opus-5-5\",\"x\":\"y", refused: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(effortVariable, test.effort)
			t.Setenv(fallbackVariable, test.fallback)
			effort, fallback, err := ModelSettings()
			if test.refused {
				if err == nil || effort != "" || fallback != "" {
					t.Fatalf("took effort %q and fallback %q: %v", effort, fallback, err)
				}
				return
			}
			if err != nil || effort != test.effort || fallback != test.fallback {
				t.Fatalf("got effort %q and fallback %q: %v", effort, fallback, err)
			}
		})
	}
}

func TestATurnsTranscriptNamesTheModelsThatServedIt(t *testing.T) {
	takeServed()
	t.Setenv(effortVariable, "medium")
	j, h, harness := newTurn(t, func(_ context.Context, _ *a2asrv.ExecutorContext, yield func(a2a.Event, error) bool) {
		Served("claude-fable-5-2")
		Served("claude-fable-5-2")
		Served("claude-opus-5-5")
		Served("not a model\nname")
		ServedFallback("text", `{"to":{"model":"claude-haiku-5-5"}}`)
		ServedFallback("fallback", `{"type":"fallback","from":{"model":"claude-fable-5-2"},"to":{"model":"claude-opus-5-6"}}`)
		ServedFallback("fallback", `not json`)
		_ = yield(status(a2a.TaskStateCompleted), nil)
	})
	events := drain(j, laneFor(j, h, harness))
	if len(events) != 2 {
		t.Fatalf("got %d events, want the note and the end", len(events))
	}
	note, ok := events[0].(*a2a.TaskStatusUpdateEvent)
	if !ok || note.Status.State != a2a.TaskStateWorking || note.Status.Message == nil {
		t.Fatalf("the first event is not a working note: %#v", events[0])
	}
	want := "[lane] this turn was served by claude-fable-5-2, claude-opus-5-5, claude-opus-5-6\n[lane] this turn ran at medium effort"
	if got := note.Status.Message.Parts[0].Text(); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if state, _ := stateOf(events[1]); state != a2a.TaskStateCompleted {
		t.Fatalf("the turn ended %q", state)
	}
	if left := takeServed(); len(left) != 0 {
		t.Fatalf("models outlived their turn: %q", left)
	}
}

func TestALaneThatNamesNoEffortSaysSo(t *testing.T) {
	t.Setenv(effortVariable, "")
	want := "[lane] this turn was served by claude-opus-5-6\n[lane] this turn ran at unknown effort"
	if got := servedNote([]string{"claude-opus-5-6"}); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestATurnWithoutAModelReplyCarriesNoNote(t *testing.T) {
	Served("claude-opus-5-5") // a reply from before the turn
	j, h, harness := newTurn(t, scripted(status(a2a.TaskStateCompleted)))
	if events := drain(j, laneFor(j, h, harness)); len(events) != 1 {
		t.Fatalf("got %d events, want the end alone", len(events))
	}
}
