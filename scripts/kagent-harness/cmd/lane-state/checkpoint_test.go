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
			if len(store.checkpoint) > 0 && string(store.checkpoint) != voidCheckpoint {
				t.Error("a later run could still take the copy")
			}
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
	for _, want := range []string{"- Agent: " + recordAgent, "- kagent session: " + recordSession + "\n", "- Harness: claude-code", "- Outcome: unfinished", unfinishedRun} {
		if !strings.Contains(during, want) {
			t.Errorf("the report of a run that is still going lacks %q:\n%s", want, during)
		}
	}
	_, report := store.recordFile(t, runsFolder+today()+"/report-")
	if !strings.Contains(report, "- Outcome: completed") || strings.Contains(report, unfinishedRun) {
		t.Fatalf("the finished run's report did not replace it:\n%s", report)
	}
}

// The copy still fits memory that did not change, so a run does not report success
// while the next one could take the notes it gave up.
func TestARunThatCannotVoidItsCopyDoesNotReportSuccess(t *testing.T) {
	for name, tc := range map[string]struct {
		refused int
		end     string
		succeed bool
	}{
		"for a moment":          {2, "old", true},
		"for good":              {3, "old", false},
		"with newer memory too": {3, "new", true},
	} {
		t.Run(name, func(t *testing.T) {
			store := newTestStore(t)
			finish(t, store, `printf old >"$LANE_MEMORY_DIR/notes"`)
			wait := looksOften(t, store, func() bool { return bytes.Contains(store.checkpoint, []byte("a detour")) })
			store.failVoid = tc.refused
			var output bytes.Buffer
			script := `printf 'a detour' >"$LANE_MEMORY_DIR/notes"; ` + wait + `printf ` + tc.end + ` >"$LANE_MEMORY_DIR/notes"; ` + doneTurn
			err := run(t.Context(), store.url, []string{"sh", "-ec", script}, nil, &output, io.Discard)
			if tc.succeed != (err == nil) || tc.succeed != strings.Contains(output.String(), `"success"`) {
				t.Fatalf("err=%v output=%q, want success=%t", err, output.String(), tc.succeed)
			}
			if store.locked {
				t.Fatal("the run kept its lease")
			}
			if tc.succeed {
				finish(t, store, `test "$(cat "$LANE_MEMORY_DIR/notes")" = `+tc.end)
			}
		})
	}
}

func TestACopyThatIsTooLargeStopsNoRun(t *testing.T) {
	previous := checkpointLimit
	t.Cleanup(func() { checkpointLimit = previous })
	store := newTestStore(t)
	finish(t, store, `printf old >"$LANE_MEMORY_DIR/notes"`)
	cutOff(t, store, "a long thought")
	checkpointLimit = 1000
	finish(t, store, `test "$(cat "$LANE_MEMORY_DIR/notes")" = old`)

	// It is not saved in the first place either. The report is written all the same.
	recording(t)
	claudeHome(t)
	store.checkpoint = nil
	wait := looksOften(t, store, func() bool { return len(store.recorded) >= 1 })
	finish(t, store, `printf 'a longer thought' >"$LANE_MEMORY_DIR/notes"; `+wait+`sleep 0.1`)
	if store.checkpoint != nil {
		t.Fatal("a copy that no run may read was saved")
	}
}

func TestACopyThatCouldNotBeReadDoesNotComeBack(t *testing.T) {
	store := newTestStore(t)
	finish(t, store, `printf old >"$LANE_MEMORY_DIR/notes"`)
	cutOff(t, store, "half a thought")
	store.failCopyReads = 1
	// It works with the last good memory, leaves it as it is, and makes the copy void.
	finish(t, store, `test "$(cat "$LANE_MEMORY_DIR/notes")" = old`)
	if store.failCopyReads != 0 {
		t.Fatal("the run did not try to read the copy")
	}
	finish(t, store, `test "$(cat "$LANE_MEMORY_DIR/notes")" = old`)
}

func TestCheckpointPrefixDoesNotChangeTheArchiveDigest(t *testing.T) {
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "notes"), []byte("a checkpoint"), 0600); err != nil {
		t.Fatal(err)
	}
	output := t.TempDir()
	plain := filepath.Join(output, "plain.tar")
	digest, err := writeArchive(workspace, plain)
	if err != nil {
		t.Fatal(err)
	}
	checkpoint := filepath.Join(output, "checkpoint.tar")
	prefix := []byte("checkpoint base\n")
	checkpointDigest, err := writeArchiveWithPrefix(workspace, checkpoint, prefix)
	if err != nil {
		t.Fatal(err)
	}
	if checkpointDigest != digest {
		t.Fatal("checkpoint envelope changed the archive digest")
	}
	canonical, err := os.ReadFile(plain)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	tar, ok := bytes.CutPrefix(saved, prefix)
	if !ok || !bytes.Equal(tar, canonical) {
		t.Fatal("checkpoint does not preserve the envelope and the archive")
	}
}
