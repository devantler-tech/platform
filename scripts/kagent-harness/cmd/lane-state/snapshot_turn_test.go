package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func testSnapshot(t *testing.T, store *stateStore) roleSnapshot {
	t.Helper()
	result, err := store.beginSnapshot(context.Background(), t.TempDir(), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func testNote(t *testing.T, turn roleSnapshot, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(turn.working, name), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func assertRestoredNotes(t *testing.T, store *stateStore, wanted map[string]string) {
	t.Helper()
	final := testSnapshot(t, store)
	for filename, want := range wanted {
		got, err := os.ReadFile(filepath.Join(final.working, filename))
		if err != nil || string(got) != want {
			t.Fatalf("%s = %q, %v; want %q", filename, got, err, want)
		}
	}
}

func TestSnapshotsShareStoreWithOnlyShortLeases(t *testing.T) {
	shortLeaseWait(t, time.Second)
	fixture := newTestStore(t)
	first, err := newStore(fixture.url)
	if err != nil {
		t.Fatal(err)
	}
	second, err := newStore(fixture.url)
	if err != nil {
		t.Fatal(err)
	}
	a, b := testSnapshot(t, first), testSnapshot(t, second)
	fixture.mu.Lock()
	if fixture.locked || fixture.releases != 2 {
		fixture.mu.Unlock()
		t.Fatal("either turn held the archive after snapshot restore")
	}
	fixture.mu.Unlock()
	testNote(t, a, "engineer.md", "first turn")
	testNote(t, b, "review.md", "second turn")

	failures := make(chan error, 2)
	start := make(chan struct{})
	retain := func(string) error {
		return os.ErrInvalid
	}
	for store, turn := range map[*stateStore]roleSnapshot{first: a, second: b} {
		go func() {
			<-start
			failures <- store.finishSnapshot(context.Background(), turn, io.Discard, retain)
		}()
	}
	close(start)
	for range 2 {
		if err := <-failures; err != nil {
			t.Fatal(err)
		}
	}
	assertRestoredNotes(t, first, map[string]string{"engineer.md": "first turn", "review.md": "second turn"})
}

func TestSnapshotConflictPreservesCandidateAndCurrentArchive(t *testing.T) {
	fixture := newTestStore(t)
	store, err := newStore(fixture.url)
	if err != nil {
		t.Fatal(err)
	}
	a, b := testSnapshot(t, store), testSnapshot(t, store)
	testNote(t, a, "same.md", "first turn")
	testNote(t, b, "same.md", "second turn")
	if err := store.finishSnapshot(context.Background(), a, io.Discard, func(string) error {
		return os.ErrInvalid
	}); err != nil {
		t.Fatal(err)
	}

	recovered := t.TempDir()
	err = store.finishSnapshot(context.Background(), b, io.Discard, func(candidate string) error {
		raw, err := os.ReadFile(candidate)
		if err != nil {
			return err
		}
		return restoreArchive(recovered, bytes.NewReader(raw))
	})
	if err == nil || !strings.Contains(err.Error(), "both turns changed") {
		t.Fatalf("got %v, want the same-file conflict", err)
	}
	if got, err := os.ReadFile(filepath.Join(recovered, "same.md")); err != nil || string(got) != "second turn" {
		t.Fatalf("private recovery = %q, %v", got, err)
	}
	assertRestoredNotes(t, store, map[string]string{"same.md": "first turn"})
}

func TestSnapshotFailedUploadKeepsFence(t *testing.T) {
	fixture := newTestStore(t)
	store, err := newStore(fixture.url)
	if err != nil {
		t.Fatal(err)
	}
	turn := testSnapshot(t, store)
	testNote(t, turn, "private.md", "unsaved turn")
	fixture.mu.Lock()
	fixture.failWrite = true
	fixture.mu.Unlock()
	retained := false
	err = store.finishSnapshot(context.Background(), turn, io.Discard, func(candidate string) error {
		retained = true
		_, err := os.Stat(candidate)
		return err
	})
	if err == nil || !retained {
		t.Fatalf("upload error %v and recovery invoked %v", err, retained)
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if !fixture.locked || !fixture.endless || fixture.writes != 0 || fixture.releases != 1 {
		t.Fatalf("failed save changed the archive or released the uncertain write fence")
	}
}

func TestSnapshotPartialUploadRetainsBothTurns(t *testing.T) {
	fixture := newTestStore(t)
	store, err := newStore(fixture.url)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	first, second := testSnapshot(t, store), testSnapshot(t, store)
	testNote(t, first, "first.md", "saved by the first turn")
	testNote(t, second, "second.md", "updated by the second turn")
	if err := store.finishSnapshot(ctx, first, io.Discard, func(string) error {
		return os.ErrInvalid
	}); err != nil {
		t.Fatal(err)
	}

	const partialBytes = 32
	fixture.mu.Lock()
	fixture.failWrite = true
	fixture.partialWriteBytes = partialBytes
	fixture.mu.Unlock()

	recovered := t.TempDir()
	var retained []byte
	err = store.finishSnapshot(ctx, second, io.Discard, func(archive string) error {
		raw, err := os.ReadFile(archive)
		if err != nil {
			return err
		}
		retained = raw
		return restoreArchive(recovered, bytes.NewReader(raw))
	})
	if err == nil || !strings.Contains(err.Error(), "save state") || errors.Is(err, errPrivateRetention) {
		t.Fatalf("want a failed canonical upload and successful recovery, got %v", err)
	}
	fixture.mu.Lock()
	partial, fenced := len(fixture.archive), fixture.locked && fixture.endless
	stageMatches := bytes.Equal(fixture.stagedArchive, retained)
	fixture.mu.Unlock()
	if partial != partialBytes || !fenced {
		t.Fatalf("canonical archive length = %d and fenced = %v after partial upload", partial, fenced)
	}
	if !stageMatches {
		t.Fatal("the complete reconciled archive was not staged before the partial upload")
	}
	for name, want := range map[string]string{
		"first.md":  "saved by the first turn",
		"second.md": "updated by the second turn",
	} {
		got, err := os.ReadFile(filepath.Join(recovered, name))
		if err != nil || string(got) != want {
			t.Errorf("recovered %s = %q, %v; want %q", name, got, err, want)
		}
	}
}

func TestSnapshotRefusesCanonicalWriteAfterIncorrectStageReadback(t *testing.T) {
	fixture := newTestStore(t)
	store, err := newStore(fixture.url)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	first := testSnapshot(t, store)
	testNote(t, first, "first.md", "committed")
	if err := store.finishSnapshot(ctx, first, io.Discard, func(string) error {
		return os.ErrInvalid
	}); err != nil {
		t.Fatal(err)
	}

	second := testSnapshot(t, store)
	testNote(t, second, "second.md", "new note")
	fixture.mu.Lock()
	canonical := bytes.Clone(fixture.archive)
	fixture.corruptStaging = true
	fixture.mu.Unlock()

	retained := false
	err = store.finishSnapshot(ctx, second, io.Discard, func(string) error {
		retained = true
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "staged archive readback") || !retained {
		t.Fatalf("expected the staging error and local recovery, got %v and retained=%v", err, retained)
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if !bytes.Equal(fixture.archive, canonical) || fixture.writes != 1 || fixture.locked {
		t.Fatal("the incorrect staged bytes changed the canonical archive or left its lease held")
	}
}

func TestHarnessTurnsOverlapAndPublishAfterSave(t *testing.T) {
	fixture := newTestStore(t)
	store, err := newStore(fixture.url)
	if err != nil {
		t.Fatal(err)
	}
	barrier := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	type result struct {
		terminal []byte
		err      error
	}
	results := make(chan result, 2)
	notes := []string{"engineer.md", "review.md"}
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	// Start the second turn while the first works, and finish each save
	// separately so this test does not wait on the store's lease retry.
	for _, name := range notes {
		ready := filepath.Join(barrier, name+".ready")
		release := filepath.Join(barrier, name+".release")
		go func() {
			// The production Claude Code wrapper starts a child and withholds
			// its terminal frame until the state's save path has completed.
			args := []string{"sh", "-ec", `printf ready > "$1"
while [ ! -f "$2" ]; do sleep 0.01; done
printf '%s' "$3" > "$LANE_MEMORY_DIR/$3"
printf '%s\n' '{"type":"result","subtype":"success"}'`,
				"fixture", ready, release, name}
			terminal, err := runWithArchiveMode(ctx, store, args, nil, io.Discard, io.Discard, &runRecord{}, func(string) error {
				return os.ErrInvalid
			})
			results <- result{terminal, err}
		}()
		for {
			if _, err := os.Stat(ready); err == nil {
				break
			}
			select {
			case <-poll.C:
			case got := <-results:
				t.Fatalf("turn ended before the barrier: %s %v", got.terminal, got.err)
			case <-ctx.Done():
				t.Fatalf("turn %s did not enter the harness", name)
			}
		}
	}
	select {
	case got := <-results:
		t.Fatalf("turn ended before the barrier: %s %v", got.terminal, got.err)
	default:
	}
	for _, name := range notes {
		if err := os.WriteFile(filepath.Join(barrier, name+".release"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		got := <-results
		if got.err != nil || !bytes.Contains(got.terminal, []byte(`"subtype":"success"`)) {
			t.Fatalf("turn got %s, %v", got.terminal, got.err)
		}
	}
	assertRestoredNotes(t, store, map[string]string{"engineer.md": "engineer.md", "review.md": "review.md"})
}

func TestHarnessWithholdsSuccessWhenPrivateRecoveryIsUnconfirmed(t *testing.T) {
	reference := newTestStore(t)
	reference.failWrite = true
	local, err := newStore(reference.url)
	if err != nil {
		t.Fatal(err)
	}
	oldTurn := testSnapshot(t, local)
	testNote(t, oldTurn, "note.md", "private")
	var wantRecovery []byte
	err = local.finishSnapshot(t.Context(), oldTurn, io.Discard, func(candidate string) error {
		var readErr error
		wantRecovery, readErr = os.ReadFile(candidate)
		return errors.Join(os.ErrPermission, readErr)
	})
	if !errors.Is(err, errPrivateRetention) || len(wantRecovery) == 0 {
		t.Fatalf("local snapshot did not offer recovery after its failed save: %v", err)
	}

	fixture := newTestStore(t)
	fixture.failWrite = true
	store, err := newStore(fixture.url)
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"sh", "-ec", `printf private > "$LANE_MEMORY_DIR/note.md"
printf '%s\n' '{"type":"result","subtype":"success"}'`}
	var scratch string
	var offeredRecovery []byte
	terminal, err := runWithArchiveMode(context.Background(), store, args, nil, io.Discard, io.Discard, &runRecord{}, func(candidate string) error {
		scratch = filepath.Dir(candidate)
		t.Cleanup(func() { _ = os.RemoveAll(scratch) })
		var readErr error
		offeredRecovery, readErr = os.ReadFile(candidate)
		return errors.Join(os.ErrPermission, readErr)
	})
	if len(terminal) != 0 || !errors.Is(err, errPrivateRetention) || scratch == "" {
		t.Fatalf("got terminal %q with error %v and scratch %q", terminal, err, scratch)
	}
	if _, err := os.Stat(filepath.Join(scratch, "candidate.tar")); err != nil {
		t.Fatalf("the harness deleted an unconfirmed private candidate: %v", err)
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if !bytes.Equal(offeredRecovery, wantRecovery) || !bytes.Equal(offeredRecovery, fixture.stagedArchive) ||
		fixture.archive != nil || !fixture.endless {
		t.Fatal("the failed save did not preserve the expected recovery archive and canonical write fence")
	}
}

func runSnapshotFixture(ctx context.Context, store *stateStore, record *runRecord, edit func(string) ([]byte, bool, error), retain func(string) error) ([]byte, error) {
	harness := func(_ context.Context, _ []string, _ io.Reader, _, _ io.Writer, workspace string, _ *runRecord) ([]byte, bool, error) {
		return edit(workspace)
	}
	return store.runWithSnapshot(ctx, ctx, harness, nil, nil, io.Discard, io.Discard, record, nil, retain)
}

func TestSnapshotHarnessMatchesLocalArchive(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	retain := func(string) error {
		t.Error("the fixture unexpectedly attempted private recovery")
		return os.ErrInvalid
	}
	reference := newTestStore(t)
	local, err := newStore(reference.url)
	if err != nil {
		t.Fatal(err)
	}
	first, second := testSnapshot(t, local), testSnapshot(t, local)
	testNote(t, first, "engineer.md", "engineer.md")
	testNote(t, second, "review.md", "review.md")
	for _, turn := range []roleSnapshot{second, first} {
		if err := local.finishSnapshot(ctx, turn, io.Discard, retain); err != nil {
			t.Fatal(err)
		}
	}
	reference.mu.Lock()
	wantArchive, wantStaged := bytes.Clone(reference.archive), bytes.Clone(reference.stagedArchive)
	reference.mu.Unlock()

	fixture := newTestStore(t)
	store, err := newStore(fixture.url)
	if err != nil {
		t.Fatal(err)
	}
	// Start the second turn while the first is still working so both restore
	// the same baseline. The first turn saves against the second turn's archive.
	terminal, err := runSnapshotFixture(ctx, store, &runRecord{}, func(workspace string) ([]byte, bool, error) {
		secondTerminal, err := runSnapshotFixture(ctx, store, &runRecord{}, func(workspace string) ([]byte, bool, error) {
			err := os.WriteFile(filepath.Join(workspace, "review.md"), []byte("review.md"), 0600)
			return []byte("second terminal"), true, err
		}, retain)
		if err != nil || string(secondTerminal) != "second terminal" {
			t.Fatalf("second turn returned %q, %v", secondTerminal, err)
		}
		err = os.WriteFile(filepath.Join(workspace, "engineer.md"), []byte("engineer.md"), 0600)
		return []byte("first terminal"), true, err
	}, retain)
	if err != nil || string(terminal) != "first terminal" {
		t.Fatalf("first turn returned %q, %v", terminal, err)
	}

	failed := &runRecord{}
	terminal, err = runSnapshotFixture(ctx, store, failed, func(workspace string) ([]byte, bool, error) {
		err := os.WriteFile(filepath.Join(workspace, "engineer.md"), []byte("unfinished edit"), 0600)
		return []byte("failed terminal"), false, err
	}, retain)
	if err != nil || string(terminal) != "failed terminal" || !failed.turnFailed {
		t.Fatalf("failed turn returned %q, %v and recorded failure %v", terminal, err, failed.turnFailed)
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if fixture.writes != 2 || fixture.releases != 5 || fixture.locked {
		t.Fatalf("writes=%d releases=%d locked=%v after two saves and a failed turn", fixture.writes, fixture.releases, fixture.locked)
	}
	if !bytes.Equal(fixture.archive, wantArchive) || !bytes.Equal(fixture.stagedArchive, wantStaged) {
		t.Fatal("the staged or canonical archive differs from the local snapshot lifecycle")
	}
}

func TestSnapshotHarnessKeepsPrivateWorkspaceWhenSerializationFails(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	fixture := newTestStore(t)
	store, err := newStore(fixture.url)
	if err != nil {
		t.Fatal(err)
	}
	const edit = "unsaved synthetic note"
	var note string
	terminal, err := runSnapshotFixture(t.Context(), store, &runRecord{}, func(workspace string) ([]byte, bool, error) {
		note = filepath.Join(workspace, "note.md")
		if err := os.WriteFile(note, []byte(edit), 0600); err != nil {
			t.Fatal(err)
		}
		// A link inside the workspace still cannot be serialized as a note.
		if err := os.Symlink("note.md", filepath.Join(workspace, "link.md")); err != nil {
			t.Fatal(err)
		}
		return []byte("success terminal"), true, nil
	}, func(string) error {
		t.Error("recovery received an incomplete candidate")
		return os.ErrInvalid
	})
	if len(terminal) != 0 || !errors.Is(err, errPrivateRetention) {
		t.Fatalf("got terminal %q with error %v, want private scratch retention", terminal, err)
	}
	if got, err := os.ReadFile(note); err != nil || string(got) != edit {
		t.Fatalf("the edited note did not survive the serialization failure: %v", err)
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if fixture.writes != 0 || fixture.stagedArchive != nil || fixture.releases != 1 || fixture.locked {
		t.Fatal("the serialization failure changed the store or held a lease")
	}
}

func TestSnapshotModeUsesShortLeasesThroughRun(t *testing.T) {
	t.Setenv("LANE_MEMORY_SAVE_MODE", "snapshot")
	fixture := newTestStore(t)
	var output bytes.Buffer
	if err := run(context.Background(), fixture.url, []string{"sh", "-ec",
		`printf note > "$LANE_MEMORY_DIR/note.md"; printf '%s\n' '{"type":"result","subtype":"success"}'`},
		nil, &output, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), `"subtype":"success"`) {
		t.Fatalf("no terminal success frame: %q", output.String())
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if fixture.writes != 1 || fixture.releases != 2 || fixture.locked {
		t.Fatal("snapshot mode should restore and commit under separate leases")
	}
}

func TestUnknownArchiveModeRejectsTheTurn(t *testing.T) {
	t.Setenv("LANE_MEMORY_SAVE_MODE", "unexpected")
	fixture := newTestStore(t)
	var output bytes.Buffer
	err := run(context.Background(), fixture.url, []string{"sh", "-ec", "printf started"},
		nil, &output, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "invalid role memory save mode") || output.Len() != 0 {
		t.Fatalf("got %q, %v; want an invalid-mode error before starting the turn", output.String(), err)
	}
}

func TestSnapshotModeKeepsNativeSessionsIndependent(t *testing.T) {
	t.Setenv("LANE_MEMORY_SAVE_MODE", "snapshot")
	shortLeaseWait(t, time.Second)
	fixture := newTestStore(t)
	first := startSession(t.Context(), t, fixture)
	second := startSession(t.Context(), t, fixture)
	for workspace, name := range map[string]string{first.workspace: "first.md", second.workspace: "second.md"} {
		if err := os.WriteFile(filepath.Join(workspace, name), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, turn := range []*laneSession{first, second} {
		if acknowledgment, err := turn.end(t, "save"); err != nil || acknowledgment != "saved\n" {
			t.Fatalf("got %q, %v; want a committed native session", acknowledgment, err)
		}
	}
	store, err := newStore(fixture.url)
	if err != nil {
		t.Fatal(err)
	}
	assertRestoredNotes(t, store, map[string]string{"first.md": "first.md", "second.md": "second.md"})
}

func TestSnapshotModeRetainsSeparateCodexSignIn(t *testing.T) {
	t.Setenv("LANE_MEMORY_SAVE_MODE", "snapshot")
	recording(t)
	fixture := newSignInFixture(t, storedSignIn)
	script := `test "$(cat "$CODEX_HOME/auth.json")" = '` + storedSignIn + `'
printf note > "$LANE_MEMORY_DIR/note.md"
` + refreshSignIn + emitNativeCompletion
	output, err := fixture.run(t.Context(), script, io.Discard)
	if err != nil || !strings.Contains(output, rootCompleted) {
		t.Fatalf("got completion %v, %v; want successful terminal frame", strings.Contains(output, rootCompleted), err)
	}
	fixture.assertSignIn(t, refreshedSignIn, 1, 1)
	fixture.assertCleaned(t)
	events := fixture.log.list()
	memorySaved := slices.Index(events, "memory save")
	memoryReleased := memorySaved + 1 + slices.Index(events[memorySaved+1:], "memory release")
	signInSaved := slices.Index(events, "sign-in save")
	signInReleased := slices.Index(events, "sign-in release")
	recorded := slices.IndexFunc(events, func(event string) bool { return strings.HasPrefix(event, "memory record ") })
	if memorySaved < 0 || memoryReleased <= memorySaved || signInSaved <= memoryReleased ||
		signInReleased <= signInSaved || recorded <= signInReleased {
		t.Fatalf("snapshot, sign-in, and run record were saved out of order: %v", events)
	}
	store, err := newStore(fixture.memory.url)
	if err != nil {
		t.Fatal(err)
	}
	assertRestoredNotes(t, store, map[string]string{"note.md": "note"})
}
