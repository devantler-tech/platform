package main

import (
	"bufio"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// laneSession drives run's --session mode the way the native harness does:
// it reads the workspace from lane-state's output and ends the turn on its input.
type laneSession struct {
	workspace string
	commands  *io.PipeWriter
	output    *bufio.Reader
	ended     chan error
}

func startSession(ctx context.Context, t *testing.T, store *testStore) *laneSession {
	t.Helper()
	input, commands := io.Pipe()
	output, writer := io.Pipe()
	t.Cleanup(func() {
		_ = commands.Close()
		_ = output.Close()
	})
	session := &laneSession{commands: commands, output: bufio.NewReader(output), ended: make(chan error, 1)}
	go func() {
		err := run(ctx, store.url, []string{"--session"}, input, writer, io.Discard)
		_ = writer.Close()
		session.ended <- err
	}()
	line, err := session.output.ReadString('\n')
	if err != nil {
		t.Fatalf("no workspace before the session ended: %v (run: %v)", err, <-session.ended)
	}
	session.workspace = strings.TrimSuffix(line, "\n")
	return session
}

// end sends one command and returns the acknowledgment and run's result.
func (s *laneSession) end(t *testing.T, command string) (string, error) {
	t.Helper()
	if _, err := io.WriteString(s.commands, command+"\n"); err != nil {
		t.Fatal(err)
	}
	acknowledgment, _ := s.output.ReadString('\n')
	select {
	case err := <-s.ended:
		return acknowledgment, err
	case <-time.After(10 * time.Second):
		t.Fatal("the session did not end after its command")
		return "", nil
	}
}

func TestSessionHandsOverRestoredStateUnderTheLease(t *testing.T) {
	store := newTestStore(t)
	held := t.TempDir()
	if err := os.WriteFile(filepath.Join(held, "cursor"), []byte("earlier"), 0600); err != nil {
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
	store.archive = archive

	session := startSession(t.Context(), t, store)
	// The workspace arrives only once the lease is held and the state restored.
	store.mu.Lock()
	locked := store.locked
	store.mu.Unlock()
	if !locked {
		t.Fatal("the workspace was handed over without the lease")
	}
	if got, err := os.ReadFile(filepath.Join(session.workspace, "cursor")); err != nil || string(got) != "earlier" {
		t.Fatalf("the workspace was handed over before the state was restored: %q %v", got, err)
	}
	if _, err := session.end(t, "release"); err != nil {
		t.Fatal(err)
	}
}

func TestSessionSavesWhenAskedAndTheNextSessionSeesIt(t *testing.T) {
	store := newTestStore(t)
	session := startSession(t.Context(), t, store)
	if err := os.WriteFile(filepath.Join(session.workspace, "cursor"), []byte("first"), 0600); err != nil {
		t.Fatal(err)
	}
	acknowledgment, err := session.end(t, "save")
	if err != nil || acknowledgment != "saved\n" {
		t.Fatalf("acknowledgment=%q err=%v, want a saved session", acknowledgment, err)
	}
	store.mu.Lock()
	if store.writes != 1 || store.releases != 1 || store.locked {
		t.Errorf("writes=%d releases=%d locked=%v, want one save and a released lease", store.writes, store.releases, store.locked)
	}
	store.mu.Unlock()
	if _, err := os.Stat(session.workspace); !os.IsNotExist(err) {
		t.Errorf("the ended session left its workspace behind: %v", err)
	}

	next := startSession(t.Context(), t, store)
	if got, err := os.ReadFile(filepath.Join(next.workspace, "cursor")); err != nil || string(got) != "first" {
		t.Fatalf("the next session did not restore the saved state: %q %v", got, err)
	}
	if _, err := next.end(t, "release"); err != nil {
		t.Fatal(err)
	}
}

func TestSessionReleaseKeepsTheStoredState(t *testing.T) {
	store := newTestStore(t)
	session := startSession(t.Context(), t, store)
	if err := os.WriteFile(filepath.Join(session.workspace, "cursor"), []byte("discarded"), 0600); err != nil {
		t.Fatal(err)
	}
	acknowledgment, err := session.end(t, "release")
	if err != nil || acknowledgment != "released\n" {
		t.Fatalf("acknowledgment=%q err=%v, want a released session", acknowledgment, err)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.writes != 0 || store.releases != 1 || store.locked {
		t.Fatalf("writes=%d releases=%d locked=%v, want no save and a released lease", store.writes, store.releases, store.locked)
	}
}

// A harness that ends or dies without a command did not complete its turn.
func TestSessionWithoutACommandReleasesWithoutSaving(t *testing.T) {
	for name, command := range map[string]string{"closed input": "", "unknown command": "commit\n"} {
		t.Run(name, func(t *testing.T) {
			store := newTestStore(t)
			session := startSession(t.Context(), t, store)
			if err := os.WriteFile(filepath.Join(session.workspace, "cursor"), []byte("discarded"), 0600); err != nil {
				t.Fatal(err)
			}
			if command != "" {
				if _, err := io.WriteString(session.commands, command); err != nil {
					t.Fatal(err)
				}
			}
			_ = session.commands.Close()
			if err := <-session.ended; err == nil {
				t.Fatal("a session without save or release reported success")
			}
			store.mu.Lock()
			defer store.mu.Unlock()
			if store.writes != 0 || store.releases != 1 {
				t.Fatalf("writes=%d releases=%d, want no save and a released lease", store.writes, store.releases)
			}
		})
	}
}

// A session whose lease is lost ends at once, without a command, so the harness
// can stop the turn; it neither saves nor releases a lease it no longer holds.
func TestSessionEndsWhenTheLeaseIsLost(t *testing.T) {
	renewal := leaseRenewal
	leaseRenewal = 20 * time.Millisecond
	t.Cleanup(func() { leaseRenewal = renewal })
	store := newTestStore(t)
	session := startSession(t.Context(), t, store)
	store.mu.Lock()
	store.token = "<1>" // Another holder's lease: renewals with this run's token fail.
	store.mu.Unlock()
	select {
	case err := <-session.ended:
		if err == nil || !strings.Contains(err.Error(), "keep state lease") {
			t.Fatalf("got %v, want the lost lease", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the session outlived its lease")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.writes != 0 || store.releases != 0 {
		t.Fatalf("writes=%d releases=%d, want neither after a lost lease", store.writes, store.releases)
	}
}

// A signal to lane-state while the turn runs releases the lease.
func TestSessionCancellationReleasesTheLease(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	store := newTestStore(t)
	session := startSession(ctx, t, store)
	cancel()
	select {
	case err := <-session.ended:
		if err == nil {
			t.Fatal("a cancelled session reported success")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the session ignored its cancellation")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.writes != 0 || store.releases != 1 {
		t.Fatalf("writes=%d releases=%d, want no save and a released lease", store.writes, store.releases)
	}
}

func TestSessionRunsNoHarnessCommand(t *testing.T) {
	store := newTestStore(t)
	err := run(t.Context(), store.url, []string{"--session", "sh", "-ec", "exit 0"}, strings.NewReader("save\n"), io.Discard, io.Discard)
	if err == nil || store.releases != 0 {
		t.Fatalf("err=%v releases=%d, want a refusal before the lease", err, store.releases)
	}
}
