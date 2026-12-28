package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// looksOften makes a run look at its memory often, and returns the shell words that wait
// until the test's store holds what the run has saved so far.
func looksOften(t *testing.T, store *testStore, holds func() bool) string {
	t.Helper()
	previous := checkpointEvery
	checkpointEvery = 10 * time.Millisecond
	marker := filepath.Join(t.TempDir(), "saved")
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
			}
			store.mu.Lock()
			done := holds()
			store.mu.Unlock()
			if done {
				_ = os.WriteFile(marker, nil, 0600)
				return
			}
		}
	}()
	t.Cleanup(func() { close(stop); <-stopped; checkpointEvery = previous })
	return `for i in $(seq 500); do test -e '` + marker + `' && break; sleep 0.02; done; test -e '` + marker + `'; `
}

// cutOff runs a turn that writes notes, waits until the store has them, and never finishes.
func cutOff(t *testing.T, store *testStore, notes string) {
	t.Helper()
	wait := looksOften(t, store, func() bool {
		return bytes.Contains(store.checkpoint, []byte(notes))
	})
	script := `printf '` + notes + `' >"$LANE_MEMORY_DIR/notes"; ` + wait + `exit 7`
	if err := run(t.Context(), store.url, []string{"sh", "-ec", script}, nil, io.Discard, io.Discard); err == nil {
		t.Fatal("the turn that was cut off reported success")
	}
	if !bytes.Contains(store.checkpoint, []byte(notes)) {
		t.Fatal("the store has no copy of the notes")
	}
}

func finish(t *testing.T, store *testStore, script string) {
	t.Helper()
	if err := run(t.Context(), store.url, []string{"sh", "-ec", script + "; " + doneTurn}, nil, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
}

func TestTheNextRunHasTheNotesOfARunThatWasCutOff(t *testing.T) {
	store := newTestStore(t)
	finish(t, store, `printf old >"$LANE_MEMORY_DIR/notes"`)
	good := bytes.Clone(store.archive)
	cutOff(t, store, "found on the way")
	if !bytes.Equal(store.archive, good) {
		t.Fatal("a run that did not finish changed the last good memory")
	}
	// A second run that is cut off before it saves anything loses nothing either.
	if err := run(t.Context(), store.url, []string{"sh", "-ec", `test "$(cat "$LANE_MEMORY_DIR/notes")" = "found on the way"; exit 7`}, nil, io.Discard, io.Discard); err == nil {
		t.Fatal("the turn that was cut off reported success")
	}
	recording(t)
	claudeHome(t)
	finish(t, store, `test "$(cat "$LANE_MEMORY_DIR/notes")" = "found on the way"`)
	if _, report := store.recordFile(t, runsFolder+today()+"/report-"); !strings.Contains(report, "notes of a run that did not finish") {
		t.Fatalf("the report does not say where the notes came from:\n%s", report)
	}
	if !bytes.Contains(store.archive, []byte("found on the way")) {
		t.Fatal("the run that finished did not save the notes as the role's memory")
	}
	finish(t, store, `test "$(cat "$LANE_MEMORY_DIR/notes")" = "found on the way"`)
}

func TestARunThatFinishesVoidsItsCopy(t *testing.T) {
	store := newTestStore(t)
	finish(t, store, `printf old >"$LANE_MEMORY_DIR/notes"`)
	wait := looksOften(t, store, func() bool { return bytes.Contains(store.checkpoint, []byte("a detour")) })
	// It ends with the memory it began with, so only the copy could bring the detour back.
	finish(t, store, `printf 'a detour' >"$LANE_MEMORY_DIR/notes"; `+wait+`printf old >"$LANE_MEMORY_DIR/notes"`)
	finish(t, store, `test "$(cat "$LANE_MEMORY_DIR/notes")" = old`)
}

func TestACopyThatIsNotWholeOrIsOldIsLeftOut(t *testing.T) {
	for name, spoil := range map[string]func(*testStore){
		"cut short": func(s *testStore) { s.checkpoint = s.checkpoint[:len(s.checkpoint)-600] },
		"empty":     func(s *testStore) { s.checkpoint = []byte{} },
		"old":       func(s *testStore) { s.checkpoint[0] ^= 1 },
	} {
		t.Run(name, func(t *testing.T) {
			store := newTestStore(t)
			finish(t, store, `printf old >"$LANE_MEMORY_DIR/notes"`)
			cutOff(t, store, "half a thought")
			spoil(store)
			finish(t, store, `test "$(cat "$LANE_MEMORY_DIR/notes")" = old; test "$(ls "$LANE_MEMORY_DIR")" = notes`)
		})
	}
}

func TestARunThatIsStillGoingHasAReport(t *testing.T) {
	recording(t)
	claudeHome(t)
	store := newTestStore(t)
	var during string
	wait := looksOften(t, store, func() bool {
		if len(store.recorded) == 0 {
			return false
		}
		file, err := store.runs.OpenFile(t.Context(), store.recorded[0], os.O_RDONLY, 0)
		if err != nil {
			return false
		}
		defer func() { _ = file.Close() }()
		data, _ := io.ReadAll(file)
		during = string(data)
		return true
	})
	if err := run(t.Context(), store.url, []string{"sh", "-ec", wait + claudeTurn("success")}, nil, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"- Agent: " + recordAgent, "- Harness: claude-code", "- Outcome: unfinished", unfinishedRun} {
		if !strings.Contains(during, want) {
			t.Errorf("the report of a run that is still going lacks %q:\n%s", want, during)
		}
	}
	_, report := store.recordFile(t, runsFolder+today()+"/report-")
	if !strings.Contains(report, "- Outcome: completed") || strings.Contains(report, unfinishedRun) {
		t.Fatalf("the finished run's report did not replace it:\n%s", report)
	}
}
