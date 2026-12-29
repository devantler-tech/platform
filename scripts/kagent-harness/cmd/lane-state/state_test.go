package main

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/webdav"
)

func TestStateSurvivesFreshProcess(t *testing.T) {
	store := newTestStore(t)
	t.Setenv("CLAUDE_CODE_ADDITIONAL_DIRECTORIES_CLAUDE_MD", "1")
	first := `
		test "$#" = 2 && test "$1" = --add-dir && test "$2" = "$LANE_MEMORY_DIR" || exit 12
		test "$CLAUDE_CODE_ADDITIONAL_DIRECTORIES_CLAUDE_MD" = 0 || exit 13
		test ! -e "$LANE_MEMORY_DIR/cursor"
		printf first >"$LANE_MEMORY_DIR/cursor"
		printf '%s\n' '{"type":"result","subtype":"success"}'
	`
	if err := run(context.Background(), store.url, []string{"sh", "-ec", first, "lane-state-test"}, nil, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	second := `test "$(cat "$LANE_MEMORY_DIR/cursor")" = first; printf second >"$LANE_MEMORY_DIR/cursor"; printf '%s\n' '{"type":"result","subtype":"success"}'`
	if err := run(context.Background(), store.url, []string{"sh", "-ec", second}, nil, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	third := `test "$(cat "$LANE_MEMORY_DIR/cursor")" = second; printf '%s\n' '{"type":"result","subtype":"success"}'`
	if err := run(context.Background(), store.url, []string{"sh", "-ec", third}, nil, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if store.writes != 2 || store.releases != 3 {
		t.Fatalf("got %d writes and %d releases, want 2 writes and 3 releases", store.writes, store.releases)
	}
}

func TestFailedSaveWithholdsSuccessAndKeepsLease(t *testing.T) {
	store := newTestStore(t)
	store.failWrite = true
	var output bytes.Buffer
	script := `printf '%s\n' '{"type":"assistant"}'; printf change >"$LANE_MEMORY_DIR/cursor"; printf '%s\n' '{"type":"result","subtype":"success"}'`
	err := run(context.Background(), store.url, []string{"sh", "-ec", script}, nil, &output, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "save state") {
		t.Fatalf("got %v, want the save failure", err)
	}
	if output.String() != "{\"type\":\"assistant\"}\n" || store.releases != 0 || !store.endless {
		t.Fatalf("stdout=%q releases=%d endless=%v", output.String(), store.releases, store.endless)
	}
}

func TestCancellationAfterSaveReleasesLeaseAndPreservesState(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	store := newTestStore(t)
	store.afterSavedBeforeUnlock = cancel
	var output bytes.Buffer
	first := `printf saved >"$LANE_MEMORY_DIR/cursor"; printf '%s\n' '{"type":"result","subtype":"success"}'`
	err := run(ctx, store.url, []string{"sh", "-ec", first}, nil, &output, io.Discard)
	if !errors.Is(err, context.Canceled) || output.Len() != 0 {
		t.Errorf("err=%v stdout=%q, want cancellation without success", err, output.String())
	}
	store.mu.Lock()
	if store.writes != 1 || store.releases != 1 || store.locked || store.endless {
		t.Errorf("writes=%d releases=%d locked=%v endless=%v, want saved state and a released lease",
			store.writes, store.releases, store.locked, store.endless)
	}
	store.mu.Unlock()
	next := `test "$(cat "$LANE_MEMORY_DIR/cursor")" = saved; printf '%s\n' '{"type":"result","subtype":"success"}'`
	if err := run(t.Context(), store.url, []string{"sh", "-ec", next}, nil, io.Discard, io.Discard); err != nil {
		t.Fatalf("the next turn could not restore the saved state: %v", err)
	}
}

func TestCancelledRunDoesNotWaitForInheritedOutputPipes(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	started := make(chan struct{}, 1)
	ended := make(chan error, 1)
	workspace := t.TempDir()
	go func() {
		// A helper may inherit Claude's output descriptors and outlive Claude.
		// It exits on its own after the test's cancellation deadline.
		command := `sleep 5 & printf '%s\n' '{"type":"assistant"}'; wait`
		_, _, err := runClaude(ctx, []string{"sh", "-ec", command}, nil, turnOutputSignal(started), io.Discard, workspace, &runRecord{})
		ended <- err
	}()
	select {
	case <-started:
	case err := <-ended:
		t.Fatalf("Claude exited before starting the turn: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("Claude did not start the turn")
	}
	cancel()
	select {
	case err := <-ended:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want the cancellation cause", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancellation waited for an inherited output descriptor")
	}
}

func TestExitedRunFailsClosedWhenDescendantKeepsOutputOpen(t *testing.T) {
	tests := []struct {
		name       string
		descendant string
	}{
		{name: "stdout", descendant: "sleep 5 2>/dev/null &"},
		{name: "stderr", descendant: "sleep 5 >/dev/null &"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newTestStore(t)
			var output bytes.Buffer
			stderr, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = stderr.Close() }()
			command := tt.descendant + `
				printf change >"$LANE_MEMORY_DIR/cursor"
				printf '%s\n' '{"type":"assistant"}' '{"type":"result","subtype":"success"}'
			`
			start := time.Now()
			err = run(t.Context(), store.url, []string{"sh", "-ec", command}, nil, &output, stderr)
			if elapsed := time.Since(start); elapsed >= 4*time.Second {
				t.Errorf("run waited %v for the descendant to exit", elapsed)
			}
			if !errors.Is(err, exec.ErrWaitDelay) {
				t.Errorf("got %v, want the inherited pipe timeout", err)
			}
			if output.String() != "{\"type\":\"assistant\"}\n" || store.writes != 0 || store.releases != 1 {
				t.Errorf("stdout=%q writes=%d releases=%d, want only assistant output and one lease release", output.String(), store.writes, store.releases)
			}
		})
	}
}

type turnOutputSignal chan<- struct{}

func (s turnOutputSignal) Write(data []byte) (int, error) {
	select {
	case s <- struct{}{}:
	default:
	}
	return len(data), nil
}

func TestBusyStorePreventsAgentStart(t *testing.T) {
	shortLeaseWait(t, 50*time.Millisecond)
	store := newTestStore(t)
	store.locked = true
	marker := filepath.Join(t.TempDir(), "started")
	err := run(context.Background(), store.url,
		[]string{"sh", "-ec", `printf started >"$1"`, "lane-state-test", marker}, nil, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "lease") || !strings.Contains(err.Error(), "busy") {
		t.Fatalf("got %v, want a lease refusal once the wait ends", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) || store.releases != 0 {
		t.Fatalf("agent started or the helper unlocked someone else's lease: %v", err)
	}
}

// Every provider's Agent of a role shares the role's store, so a run that finds
// another run's lease waits a while for it rather than failing at once, and
// then starts from the state that run saved.
func TestBusyStoreStartsTheAgentOnceReleased(t *testing.T) {
	shortLeaseWait(t, time.Minute)
	store := newTestStore(t)
	store.locked = true
	// The other run saves while this one waits, and then releases its lease.
	held := t.TempDir()
	if err := os.WriteFile(filepath.Join(held, "cursor"), []byte("saved by the other run"), 0600); err != nil {
		t.Fatal(err)
	}
	saved := filepath.Join(t.TempDir(), "state.tar")
	if _, err := writeArchive(held, saved); err != nil {
		t.Fatal(err)
	}
	archive, err := os.ReadFile(saved)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(100 * time.Millisecond)
		store.mu.Lock()
		store.archive = archive
		store.mu.Unlock()
		time.Sleep(100 * time.Millisecond)
		store.mu.Lock()
		store.locked = false
		store.mu.Unlock()
	}()
	var notice bytes.Buffer
	script := `test "$(cat "$LANE_MEMORY_DIR/cursor")" = "saved by the other run"; printf '%s\n' '{"type":"result","subtype":"success"}'`
	if err := run(context.Background(), store.url, []string{"sh", "-ec", script}, nil, io.Discard, &notice); err != nil {
		t.Fatal(err)
	}
	if strings.Count(notice.String(), "another run holds the role's memory") != 1 {
		t.Fatalf("stderr=%q, want one line saying the run waits", notice.String())
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.releases != 1 || store.locked {
		t.Fatalf("releases=%d locked=%v, want the waiting run's own lease released", store.releases, store.locked)
	}
}

// A waiting run holds a worker, so it waits minutes, not the length of the
// lease it waits for: a role's long run must not let its later firings take
// every worker (platform#6903). The wait still spans a few retries, so a run
// that is saving as this one starts is not refused.
func TestTheWaitAndTheLeaseAreShort(t *testing.T) {
	if leaseTime != "Second-1800" || leaseLength < 6*leaseRenewal {
		t.Fatalf("leaseTime=%s leaseRenewal=%s, want half an hour of several renewals", leaseTime, leaseRenewal)
	}
	if leaseWait != 10*time.Minute || leaseWait < 3*leaseRetry {
		t.Fatalf("leaseWait=%s leaseRetry=%s, want a ten-minute wait of several retries", leaseWait, leaseRetry)
	}
}

func TestCancellationEndsTheWaitForALease(t *testing.T) {
	shortLeaseWait(t, time.Hour)
	// A wait between attempts that ignored the cancellation would hold the run
	// for this long, past kagent's grace period for ending it.
	leaseRetry = time.Hour
	store := newTestStore(t)
	store.locked = true
	// Cancel the run once it says it waits, so the cancellation lands in the wait.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	marker := filepath.Join(t.TempDir(), "started")
	ended := make(chan error, 1)
	go func() {
		ended <- run(ctx, store.url,
			[]string{"sh", "-ec", `printf started >"$1"`, "lane-state-test", marker}, nil, io.Discard, cancelOnWrite(cancel))
	}()
	select {
	case err := <-ended:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want the cancellation", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the wait did not end at the cancellation")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if _, err := os.Stat(marker); !os.IsNotExist(err) || store.releases != 0 {
		t.Fatalf("agent started or the helper unlocked someone else's lease: %v", err)
	}
}

func TestALeaseFreedBeforeTheDeadlineIsTaken(t *testing.T) {
	// Attempts fall near 0, 800 ms and 1.6 s, before the 2 s deadline. Release
	// between the last two attempts to leave room for runner scheduling delays.
	shortLeaseWait(t, 2*time.Second)
	leaseRetry = 800 * time.Millisecond
	store := newTestStore(t)
	store.locked = true
	go func() {
		time.Sleep(1200 * time.Millisecond)
		store.mu.Lock()
		store.locked = false
		store.mu.Unlock()
	}()
	script := `printf '%s\n' '{"type":"result","subtype":"success"}'`
	if err := run(context.Background(), store.url, []string{"sh", "-ec", script}, nil, io.Discard, io.Discard); err != nil {
		t.Fatalf("got %v, want the lease taken before the deadline", err)
	}
}

func TestLeaseDeadlineBoundsARequestInFlight(t *testing.T) {
	for _, name := range []string{"slow locked response", "release after the deadline"} {
		t.Run(name, func(t *testing.T) {
			shortLeaseWait(t, 300*time.Millisecond)
			leaseRetry = 50 * time.Millisecond
			store := newTestStore(t)
			store.locked = true
			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "LOCK" && attempts.Add(1) > 1 {
					delay := time.NewTimer(time.Second)
					defer delay.Stop()
					select {
					case <-r.Context().Done():
						return
					case <-delay.C:
					}
					if name == "release after the deadline" {
						store.mu.Lock()
						store.locked = false
						store.mu.Unlock()
					}
				}
				store.serve(w, r)
			}))
			defer server.Close()

			marker := filepath.Join(t.TempDir(), "started")
			start := time.Now()
			err := run(t.Context(), server.URL,
				[]string{"sh", "-ec", `printf started >"$1"; printf '%s\n' '{"type":"result","subtype":"success"}'`, "lane-state-test", marker},
				nil, io.Discard, io.Discard)
			elapsed := time.Since(start)
			if attempts.Load() < 2 {
				t.Fatal("the test did not reach a retry")
			}
			if err == nil || !strings.Contains(err.Error(), "busy") || elapsed >= 800*time.Millisecond {
				t.Errorf("got %v after %v, want a busy refusal before the delayed response", err, elapsed)
			}
			store.mu.Lock()
			defer store.mu.Unlock()
			if _, err := os.Stat(marker); !os.IsNotExist(err) || store.releases != 0 {
				t.Errorf("agent started or the helper unlocked a lease: %v", err)
			}
		})
	}
}

// Until its token is safe, a run holds the lease for only a few minutes and
// sends the store nothing with the token: after a restart the store can hand
// the same token to another run, and it matches a refresh or an UNLOCK by the
// token alone. A run that cannot use the lease leaves it to lapse; one that can
// takes it for its full length.
func TestALeaseIsShortUntilItsTokenIsSafe(t *testing.T) {
	if pendingTime != "Second-720" {
		t.Fatalf("pendingTime=%s, want twelve minutes", pendingTime)
	}
	for name, test := range map[string]struct {
		ahead  time.Duration
		cancel bool
	}{
		"safe token":                  {ahead: -2 * time.Minute},
		"token too far ahead":         {ahead: 20 * time.Minute},
		"cancelled while token waits": {ahead: 2 * time.Minute, cancel: true},
	} {
		t.Run(name, func(t *testing.T) {
			store := newTestStore(t)
			store.token = fmt.Sprintf("<%d>", time.Now().Add(test.ahead).Unix())
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			// The run announces the token's wait just before it starts; cancel
			// it then, so the cancellation lands in that wait.
			notice := io.Discard
			if test.cancel {
				notice = cancelOnWrite(cancel)
			}

			marker := filepath.Join(t.TempDir(), "started")
			start := time.Now()
			err := run(ctx, store.url,
				[]string{"sh", "-ec", `printf started >"$1"; printf '%s\n' '{"type":"result","subtype":"success"}'`, "lane-state-test", marker},
				nil, io.Discard, notice)
			store.mu.Lock()
			defer store.mu.Unlock()
			_, statErr := os.Stat(marker)
			if test.ahead < 0 {
				if err != nil || statErr != nil || len(store.timeouts) < 2 || !slices.Equal(store.timeouts[:2], []string{pendingTime, leaseTime}) {
					t.Fatalf("err=%v started=%v timeouts=%q, want the lease taken short, then for its full length", err, statErr == nil, store.timeouts)
				}
				return
			}
			if err == nil || time.Since(start) > 5*time.Second {
				t.Fatalf("got %v after %v, want a prompt refusal", err, time.Since(start))
			}
			if test.cancel != errors.Is(err, context.Canceled) {
				t.Fatalf("got %v, want the cancellation only where the run was cancelled in the token's wait", err)
			}
			if !os.IsNotExist(statErr) {
				t.Errorf("the agent started on a lease it could not use: %v", statErr)
			}
			if !store.locked || store.releases != 0 || !slices.Equal(store.timeouts, []string{pendingTime}) {
				t.Errorf("locked=%t releases=%d timeouts=%q, want the short lease left to lapse and nothing sent with its token (%v)",
					store.locked, store.releases, store.timeouts, err)
			}
		})
	}
}

func shortLeaseWait(t *testing.T, limit time.Duration) {
	t.Helper()
	retry, wait := leaseRetry, leaseWait
	leaseRetry, leaseWait = 10*time.Millisecond, limit
	t.Cleanup(func() { leaseRetry, leaseWait = retry, wait })
}

func TestTruncatedArchivePreventsAgentStart(t *testing.T) {
	store := newTestStore(t)
	store.archive = []byte{}
	marker := filepath.Join(t.TempDir(), "started")
	err := run(context.Background(), store.url,
		[]string{"sh", "-ec", `printf started >"$1"`, "lane-state-test", marker}, nil, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "restore state") {
		t.Fatalf("got %v, want the archive restore to fail", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) || store.writes != 0 {
		t.Fatalf("agent started or the helper wrote to the damaged archive: %v", err)
	}
}

// Claude Code loads the skills, commands, agents and plugin settings of an added
// folder's .claude, so stored state that holds one would configure every later run.
func TestStateCannotHoldClaudeConfiguration(t *testing.T) {
	for _, name := range []string{".claude", ".claude/skills/note/SKILL.md"} {
		var archive bytes.Buffer
		writer := tar.NewWriter(&archive)
		header := &tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0700}
		if strings.HasSuffix(name, ".md") {
			header = &tar.Header{Name: name, Typeflag: tar.TypeReg, Size: 4, Mode: 0600}
		}
		if err := writer.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if header.Typeflag == tar.TypeReg {
			if _, err := io.WriteString(writer, "note"); err != nil {
				t.Fatal(err)
			}
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		if err := restoreArchive(t.TempDir(), &archive); err == nil || !strings.Contains(err.Error(), ".claude") {
			t.Fatalf("restored %s: %v", name, err)
		}
	}

	store := newTestStore(t)
	script := `mkdir -p "$LANE_MEMORY_DIR/.claude/skills/note" && printf note >"$LANE_MEMORY_DIR/.claude/skills/note/SKILL.md"
		printf '%s\n' '{"type":"result","subtype":"success"}'`
	err := run(context.Background(), store.url, []string{"sh", "-ec", script}, nil, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), ".claude") || store.writes != 0 {
		t.Fatalf("saved a .claude folder: err=%v writes=%d", err, store.writes)
	}
	// A nested .claude is no added folder's own configuration; notes may name one.
	nested := `mkdir -p "$LANE_MEMORY_DIR/notes/.claude" && printf '%s\n' '{"type":"result","subtype":"success"}'`
	if err := run(context.Background(), store.url, []string{"sh", "-ec", nested}, nil, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
}

func TestArchiveCannotReadOrWriteOutsideState(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "workspace")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	for _, entry := range []*tar.Header{
		{Name: "../outside", Typeflag: tar.TypeReg, Size: 4, Mode: 0600},
		{Name: "outside", Typeflag: tar.TypeSymlink, Linkname: "../outside", Mode: 0600},
	} {
		var archive bytes.Buffer
		writer := tar.NewWriter(&archive)
		if err := writer.WriteHeader(entry); err != nil {
			t.Fatal(err)
		}
		if entry.Typeflag == tar.TypeReg {
			if _, err := io.WriteString(writer, "fake"); err != nil {
				t.Fatal(err)
			}
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		if err := restoreArchive(root, &archive); err == nil {
			t.Fatal("accepted a link or a path outside the state directory")
		}
	}
	if _, err := os.Stat(filepath.Join(parent, "outside")); !os.IsNotExist(err) {
		t.Fatalf("archive escaped the workspace: %v", err)
	}
}

type testStore struct {
	url           string
	folder        string
	object        string
	name          string
	log           *eventLog
	archive       []byte
	stagedArchive []byte
	// checkpoint is the copy a run keeps while it works (checkpoint.go).
	checkpoint []byte
	// failVoid refuses that many attempts to void the copy.
	failVoid int
	// failCopyReads refuses that many attempts to read the copy.
	failCopyReads  int
	corruptStaging bool
	owner          string
	token          string
	locked         bool
	endless        bool
	failWrite      bool
	// timedWrites also takes a write under a lease that ends by itself, as the save
	// of a renewed sign-in in the middle of a run. A run's last save never needs it.
	timedWrites bool
	// failRenewals leaves that many renewals without an answer.
	failRenewals           int
	partialWriteBytes      int64
	afterSavedBeforeUnlock func()
	// timeouts lists the Timeout of each LOCK the store accepts, in order.
	timeouts []string
	writes   int
	releases int
	// runs is the store's runs/ folder, served by a real WebDAV handler.
	// recorded lists each file written there, in order. failRecord refuses those
	// writes, and badListing answers a listing that does not name runs/.
	runs       webdav.FileSystem
	runsServer http.Handler
	recorded   []string
	failRecord bool
	failReport bool // Refuse report uploads while accepting rows.
	badListing bool
	mu         sync.Mutex
	// delay holds a method's answer back; a request its client gave up on
	// gets none and changes nothing.
	delay map[string]time.Duration
}

func newTestStore(t *testing.T) *testStore {
	t.Helper()
	store := &testStore{token: fmt.Sprintf("<%d>", time.Now().Add(-2*time.Minute).Unix()), folder: stateFolder, object: stateObject, name: "memory"}
	store.runs = webdav.NewMemFS()
	store.runsServer = &webdav.Handler{FileSystem: store.runs, LockSystem: webdav.NewMemLS()}
	server := httptest.NewServer(http.HandlerFunc(store.serve))
	t.Cleanup(server.Close)
	store.url = server.URL
	return store
}

func (s *testStore) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.Header.Get("Authorization") != "Basic kagent-credential-injected" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if wait := s.delay[r.Method]; wait > 0 {
		select {
		case <-time.After(wait):
		case <-r.Context().Done():
			return
		}
	}
	if strings.HasPrefix(r.URL.Path, runsFolder) {
		s.serveRuns(w, r)
		return
	}
	if s.object == stateObject && r.URL.Path == checkpointObject {
		s.serveCheckpoint(w, r)
		return
	}
	staging := s.object == stateObject && r.URL.Path == stagedSnapshotObject
	switch r.Method {
	case http.MethodOptions:
		if s.writes != 0 && s.afterSavedBeforeUnlock != nil {
			s.afterSavedBeforeUnlock()
			s.afterSavedBeforeUnlock = nil
		}
		w.WriteHeader(http.StatusOK)
	case "PROPFIND":
		w.WriteHeader(http.StatusMultiStatus)
	case "LOCK":
		s.lock(w, r)
	case "UNLOCK":
		if !s.locked || r.Header.Get("Lock-Token") != s.token {
			w.WriteHeader(http.StatusLocked)
			return
		}
		s.locked, s.endless = false, false
		s.releases++
		s.record("release")
		w.WriteHeader(http.StatusNoContent)
	case http.MethodGet:
		if (!staging && r.URL.Path != s.object) || !s.locked {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		archive := s.archive
		if staging {
			archive = s.stagedArchive
		}
		if archive == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(archive)
	case http.MethodPut:
		if !s.locked || (!s.endless && !s.timedWrites) || (!staging && r.URL.Path != s.object) || r.Header.Get("If") != "("+s.token+")" {
			w.WriteHeader(http.StatusLocked)
			return
		}
		if staging {
			data, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if s.corruptStaging {
				data = []byte("incomplete staged archive")
			}
			s.stagedArchive = data
			w.WriteHeader(http.StatusCreated)
			return
		}
		if s.failWrite {
			if s.partialWriteBytes > 0 {
				data, err := io.ReadAll(io.LimitReader(r.Body, s.partialWriteBytes))
				if err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				s.archive = data
			}
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		s.archive = data
		s.writes++
		s.record("save")
		w.WriteHeader(http.StatusCreated)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *testStore) serveCheckpoint(w http.ResponseWriter, r *http.Request) {
	switch {
	case !s.locked:
		w.WriteHeader(http.StatusForbidden)
	case r.Method == http.MethodGet && s.failCopyReads > 0:
		s.failCopyReads--
		w.WriteHeader(http.StatusInternalServerError)
	case r.Method == http.MethodGet && s.checkpoint == nil:
		w.WriteHeader(http.StatusNotFound)
	case r.Method == http.MethodGet:
		_, _ = w.Write(s.checkpoint)
	case r.Method == http.MethodPut && r.Header.Get("If") == "("+s.token+")":
		data, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if string(data) == voidCheckpoint && s.failVoid > 0 {
			s.failVoid--
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		s.checkpoint = data
		w.WriteHeader(http.StatusCreated)
	default:
		w.WriteHeader(http.StatusLocked)
	}
}

func (s *testStore) lock(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != s.folder {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if precondition := r.Header.Get("If"); precondition != "" {
		if !s.locked || precondition != "("+s.token+")" {
			w.WriteHeader(http.StatusLocked)
			return
		}
		if s.failRenewals > 0 {
			s.failRenewals--
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
	} else {
		var payload struct {
			Owner string `xml:"owner"`
		}
		if s.locked || xml.NewDecoder(r.Body).Decode(&payload) != nil || payload.Owner == "" {
			w.WriteHeader(http.StatusLocked)
			return
		}
		s.locked, s.owner = true, payload.Owner
		s.record("lock")
	}
	timeout := r.Header.Get("Timeout")
	s.timeouts = append(s.timeouts, timeout)
	if r.Header.Get("If") != "" && timeout != "Infinite" {
		s.record("renew")
	}
	s.endless = timeout == "Infinite"
	if s.endless {
		timeout = "Second-0"
	}
	w.Header().Set("Lock-Token", s.token)
	_, _ = fmt.Fprintf(w, "<prop><lockdiscovery><activelock><owner>%s</owner><timeout>%s</timeout></activelock></lockdiscovery></prop>", s.owner, timeout)
}

// cancelOnWrite cancels a run when it writes to the stream it is given.
type cancelOnWrite context.CancelFunc

func (c cancelOnWrite) Write(data []byte) (int, error) {
	c()
	return len(data), nil
}

// eventLog records what two stores saw, in order, so a test can tell which
// lease a run took first.
type eventLog struct {
	mu     sync.Mutex
	events []string
}

func (l *eventLog) list() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

// record is called with the store's own lock held.
func (s *testStore) record(event string) {
	if s.log == nil {
		return
	}
	s.log.mu.Lock()
	s.log.events = append(s.log.events, s.name+" "+event)
	s.log.mu.Unlock()
}
