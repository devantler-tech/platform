package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Keep run cleanup and the Codex requirements file inside the test directory.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "lane-state-test.")
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	dataFolder = dir
	codexRequirements = filepath.Join(dir, "requirements.toml")
	// The end of a run clears dataFolder/work, so a test must never see the real one: agents
	// run these tests inside a run.
	dataFolder = filepath.Join(dir, "no-data-folder")
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// Test values in the shape of a Codex sign-in; neither is a real credential.
const (
	storedSignIn    = `{"tokens":{"id_token":"stored-id","access_token":"stored-access","refresh_token":"stored-refresh"}}`
	refreshedSignIn = `{"tokens":{"id_token":"new-id","access_token":"new-access","refresh_token":"new-refresh"}}`
	rootCompleted   = `"threadId":"root","turn":{"id":"main","status":"completed"}`
)

type signInFixture struct {
	memory, signIn *testStore
	home           string
	requirements   string
	log            *eventLog
}

// newSignInFixture serves a role store and a sign-in store holding auth, and
// gives the run its own CODEX_HOME and requirements file.
func newSignInFixture(t *testing.T, auth string) *signInFixture {
	t.Helper()
	log := &eventLog{}
	memory := newTestStore(t)
	memory.log = log
	signIn := newTestStore(t)
	signIn.folder, signIn.object, signIn.name, signIn.log = signInFolder, signInObject, "sign-in", log
	if auth != "" {
		signIn.archive = []byte(auth)
	}
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	requirements := filepath.Join(t.TempDir(), "requirements.toml")
	t.Setenv("TEST_REQUIREMENTS", requirements)
	previous := codexRequirements
	codexRequirements = requirements
	t.Cleanup(func() { codexRequirements = previous })
	return &signInFixture{memory: memory, signIn: signIn, home: home, requirements: requirements, log: log}
}

func (f *signInFixture) run(ctx context.Context, script string, stderr io.Writer) (string, error) {
	var output bytes.Buffer
	args := []string{"--codex-stdio", "--sign-in", f.signIn.url, "sh", "-ec", script}
	err := run(ctx, f.memory.url, args, strings.NewReader(nativeStart), &output, stderr)
	return output.String(), err
}

// assertCleaned checks the run left neither the sign-in nor the requirements.
func (f *signInFixture) assertCleaned(t *testing.T) {
	t.Helper()
	for _, path := range []string{filepath.Join(f.home, "auth.json"), f.requirements} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is still there after the run (%v)", filepath.Base(path), err)
		}
	}
}

func (f *signInFixture) assertSignIn(t *testing.T, want string, writes, releases int) {
	t.Helper()
	f.signIn.mu.Lock()
	defer f.signIn.mu.Unlock()
	if string(f.signIn.archive) != want || f.signIn.writes != writes || f.signIn.releases != releases {
		t.Errorf("sign-in store: refreshed=%v writes=%d releases=%d, want refreshed=%v writes=%d releases=%d",
			string(f.signIn.archive) == refreshedSignIn, f.signIn.writes, f.signIn.releases, want == refreshedSignIn, writes, releases)
	}
}

const refreshSignIn = `printf '%s' '` + refreshedSignIn + `' >"$CODEX_HOME/auth.json"` + "\n"

func TestSignInRunRestoresSelectsAndSavesTheRefreshedSignIn(t *testing.T) {
	f := newSignInFixture(t, storedSignIn)
	script := `
		test "$(cat "$CODEX_HOME/auth.json")" = '` + storedSignIn + `'
		test "$(ls -l "$CODEX_HOME/auth.json" | cut -c1-10)" = -rw-------
		grep -Fxq '[model_providers.kagent-openai]' "$TEST_REQUIREMENTS"
		grep -Fxq 'name = "OpenAI"' "$TEST_REQUIREMENTS"
		grep -Fxq 'wire_api = "responses"' "$TEST_REQUIREMENTS"
		grep -Fxq 'requires_openai_auth = true' "$TEST_REQUIREMENTS"
		! grep -Eq 'env_key|base_url' "$TEST_REQUIREMENTS"
	` + refreshSignIn + emitNativeCompletion
	output, err := f.run(t.Context(), script, io.Discard)
	if err != nil || !strings.Contains(output, rootCompleted) {
		t.Fatalf("err=%v, want the run's success reported (completion reported: %v)", err, strings.Contains(output, rootCompleted))
	}
	f.assertSignIn(t, refreshedSignIn, 1, 1)
	f.assertCleaned(t)
	want := []string{"sign-in lock", "sign-in renew", "memory lock", "memory renew", "memory release", "sign-in save", "sign-in release"}
	if got := f.log.list(); !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// Codex has spent the stored refresh token once it refreshes, so the new one
// is saved whatever becomes of the run.
func TestTheRefreshedSignInIsSavedWhateverTheOutcome(t *testing.T) {
	for _, test := range []struct {
		name, script string
		cancel       bool
	}{
		{"failed turn", refreshSignIn + strings.Replace(emitNativeCompletion,
			`"turn":{"id":"main","status":"completed"}`, `"turn":{"id":"main","status":"failed"}`, 1), false},
		{"process exit", refreshSignIn + "exit 3\n", false},
		{"signal", refreshSignIn + "echo refreshed >&2\nsleep 5\n", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newSignInFixture(t, storedSignIn)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			stderr := io.Discard
			if test.cancel {
				stderr = cancelOnWrite(cancel)
			}
			output, err := f.run(ctx, `printf changed >"$LANE_MEMORY_DIR/cursor"`+"\n"+test.script, stderr)
			if strings.Contains(output, rootCompleted) {
				t.Fatal("a run that did not complete reported success")
			}
			if test.cancel && !errors.Is(err, context.Canceled) {
				t.Fatalf("got %v, want the cancellation", err)
			}
			f.assertSignIn(t, refreshedSignIn, 1, 1)
			f.assertCleaned(t)
			if f.memory.writes != 0 || f.memory.releases != 1 {
				t.Fatalf("memory store: writes=%d releases=%d, want the role's memory released unsaved", f.memory.writes, f.memory.releases)
			}
		})
	}
}

// The driver stops the process seconds after a turn's last frame, so a failed
// turn's frame reaches it only once the refreshed sign-in is saved and released.
func TestAFailedTurnIsReportedAfterTheSignInIsSaved(t *testing.T) {
	f := newSignInFixture(t, storedSignIn)
	failed := strings.Replace(emitNativeCompletion,
		`"turn":{"id":"main","status":"completed"}`, `"turn":{"id":"main","status":"failed"}`, 1)
	output := &loggedWriter{log: f.log}
	args := []string{"--codex-stdio", "--sign-in", f.signIn.url, "sh", "-ec", refreshSignIn + failed}
	err := run(t.Context(), f.memory.url, args, strings.NewReader(nativeStart), output, io.Discard)
	if err != nil || !strings.Contains(output.String(), `"status":"failed"`) {
		t.Fatalf("err=%v, want the failed turn passed on (reported: %v)", err, strings.Contains(output.String(), `"status":"failed"`))
	}
	got := f.log.list()
	reported := slices.Index(got, "output")
	if reported < 0 || slices.Index(got, "sign-in save") > reported || slices.Index(got, "sign-in release") > reported ||
		slices.Index(got, "sign-in save") < 0 || slices.Index(got, "sign-in release") < 0 {
		t.Fatalf("got %q, want the sign-in saved and released before the output", got)
	}
}

// A run that waits hours for its role's memory keeps renewing the sign-in it
// holds, so the sign-in's lease cannot lapse before the run even starts.
func TestTheSignInIsRenewedWhileTheRunWaitsForMemory(t *testing.T) {
	shortLeaseWait(t, time.Minute)
	shortRenewal(t)
	f := newSignInFixture(t, storedSignIn)
	f.memory.locked = true
	go func() {
		time.Sleep(300 * time.Millisecond)
		f.memory.mu.Lock()
		f.memory.locked = false
		f.memory.mu.Unlock()
	}()
	output, err := f.run(t.Context(), emitNativeCompletion, io.Discard)
	if err != nil || !strings.Contains(output, rootCompleted) {
		t.Fatalf("err=%v, want the run's success reported (completion reported: %v)", err, strings.Contains(output, rootCompleted))
	}
	got := f.log.list()
	renewed, memory := slices.Index(got, "sign-in renew"), slices.Index(got, "memory lock")
	if renewed < 0 || memory < 0 || renewed > memory {
		t.Fatalf("got %q, want the sign-in renewed while the run waited for memory", got)
	}
}

// A run that loses its sign-in stops waiting for memory: it could not save a
// sign-in Codex refreshed.
func TestALostSignInStopsTheWaitForMemory(t *testing.T) {
	shortLeaseWait(t, time.Minute)
	shortRenewal(t)
	f := newSignInFixture(t, storedSignIn)
	f.memory.locked = true
	go func() {
		time.Sleep(100 * time.Millisecond)
		f.signIn.mu.Lock()
		f.signIn.locked = false
		f.signIn.mu.Unlock()
	}()
	done := make(chan error, 1)
	go func() {
		_, err := f.run(t.Context(), "exit 1\n", io.Discard)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "keep the sign-in lease") {
			t.Fatalf("got %v, want the lost sign-in reported", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the run kept waiting for memory after it lost its sign-in")
	}
	if slices.Contains(f.log.list(), "memory lock") {
		t.Fatal("the run took its role's memory after it lost its sign-in")
	}
	f.assertCleaned(t)
}

// A run can leave a FIFO where its sign-in was; reading it must not block the
// cleanup that releases the sign-in for every other run.
func TestAFIFOInPlaceOfTheSignInDoesNotBlockCleanup(t *testing.T) {
	f := newSignInFixture(t, storedSignIn)
	script := `rm "$CODEX_HOME/auth.json"; mkfifo "$CODEX_HOME/auth.json"` + "\n" + emitNativeCompletion
	done := make(chan error, 1)
	go func() {
		_, err := f.run(t.Context(), script, io.Discard)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("got %v, want the FIFO refused", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the cleanup blocked on a FIFO in place of the sign-in")
	}
	f.assertCleaned(t)
	f.assertSignIn(t, storedSignIn, 0, 1)
}

func shortRenewal(t *testing.T) {
	t.Helper()
	renewal := leaseRenewal
	leaseRenewal = 20 * time.Millisecond
	t.Cleanup(func() { leaseRenewal = renewal })
}

// loggedWriter records in the run's event log when the failed turn is passed on.
type loggedWriter struct {
	bytes.Buffer
	log    *eventLog
	logged bool
}

func (w *loggedWriter) Write(p []byte) (int, error) {
	if !w.logged && bytes.Contains(p, []byte(`"status":"failed"`)) {
		w.logged = true
		w.log.mu.Lock()
		w.log.events = append(w.log.events, "output")
		w.log.mu.Unlock()
	}
	return w.Buffer.Write(p)
}

func TestASignInCodexDidNotRefreshIsNotSaved(t *testing.T) {
	for _, test := range []struct {
		name, change string
		notice       bool
	}{
		{"unchanged", "", false},
		{"not JSON", `printf '{' >"$CODEX_HOME/auth.json"`, true},
		{"no refresh token", `printf '%s' '{"tokens":{"access_token":"new-access"}}' >"$CODEX_HOME/auth.json"`, true},
		{"removed", `rm "$CODEX_HOME/auth.json"`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newSignInFixture(t, storedSignIn)
			var stderr bytes.Buffer
			if _, err := f.run(t.Context(), test.change+"\n"+emitNativeCompletion, &stderr); err != nil {
				t.Fatal(err)
			}
			f.assertSignIn(t, storedSignIn, 0, 1)
			f.assertCleaned(t)
			if noticed := strings.Contains(stderr.String(), "is not a sign-in"); noticed != test.notice {
				t.Fatalf("notice %q, want one: %v", stderr.String(), test.notice)
			}
			if strings.Contains(stderr.String(), "access") || strings.Contains(stderr.String(), "refresh_token") {
				t.Fatal("the notice shows the sign-in's contents")
			}
		})
	}
}

// A refreshed sign-in that cannot be saved keeps its lease endless, so no
// later run restores the refresh token Codex already spent.
func TestAFailedSignInSaveKeepsItsLease(t *testing.T) {
	f := newSignInFixture(t, storedSignIn)
	f.signIn.failWrite = true
	output, err := f.run(t.Context(), refreshSignIn+emitNativeCompletion, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "save the sign-in") || strings.Contains(output, rootCompleted) {
		t.Fatalf("err=%v completion reported=%v, want the save failure and no success", err, strings.Contains(output, rootCompleted))
	}
	f.signIn.mu.Lock()
	if f.signIn.releases != 0 || !f.signIn.endless {
		t.Errorf("sign-in releases=%d endless=%v, want the fenced lease kept", f.signIn.releases, f.signIn.endless)
	}
	f.signIn.mu.Unlock()
	f.assertCleaned(t)
	if f.memory.releases != 1 {
		t.Fatalf("memory releases=%d, want the role's memory released", f.memory.releases)
	}
}

// A save that takes most of its time still leaves the release its own, so the
// next run finds the sign-in free instead of waiting for an endless lease.
func TestASlowSignInSaveStillReleasesItsLease(t *testing.T) {
	saveTime := signInSaveTime
	signInSaveTime = 2 * time.Second
	t.Cleanup(func() { signInSaveTime = saveTime })
	f := newSignInFixture(t, storedSignIn)
	f.signIn.delay = map[string]time.Duration{http.MethodPut: 1400 * time.Millisecond, "UNLOCK": 1200 * time.Millisecond}
	output, err := f.run(t.Context(), refreshSignIn+emitNativeCompletion, io.Discard)
	if err != nil || !strings.Contains(output, rootCompleted) {
		t.Fatalf("err=%v completion reported=%v, want the run to succeed", err, strings.Contains(output, rootCompleted))
	}
	f.signIn.mu.Lock()
	defer f.signIn.mu.Unlock()
	if f.signIn.writes != 1 || f.signIn.releases != 1 || f.signIn.endless {
		t.Fatalf("sign-in writes=%d releases=%d endless=%v, want it saved and released", f.signIn.writes, f.signIn.releases, f.signIn.endless)
	}
}

// The sign-in comes before the role's memory: a run never holds the memory
// while it waits for the sign-in, and one that cannot get the memory gives the
// sign-in back.
func TestTheSignInIsTakenBeforeTheRoleMemory(t *testing.T) {
	t.Run("sign-in busy", func(t *testing.T) {
		shortLeaseWait(t, 50*time.Millisecond)
		f := newSignInFixture(t, storedSignIn)
		f.signIn.locked = true
		marker := filepath.Join(t.TempDir(), "started")
		var stderr bytes.Buffer
		_, err := f.run(t.Context(), `printf started >"`+marker+`"`, &stderr)
		if err == nil || !strings.Contains(err.Error(), "sign-in lease") {
			t.Fatalf("got %v, want the sign-in lease refusal", err)
		}
		if !strings.Contains(stderr.String(), "another run holds the sign-in") {
			t.Fatalf("notice %q, want the sign-in named", stderr.String())
		}
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("Codex started without the sign-in")
		}
		if got := f.log.list(); len(got) != 0 {
			t.Fatalf("got %q, want no lease taken", got)
		}
	})
	t.Run("memory busy", func(t *testing.T) {
		shortLeaseWait(t, 50*time.Millisecond)
		f := newSignInFixture(t, storedSignIn)
		f.memory.locked = true
		_, err := f.run(t.Context(), emitNativeCompletion, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "state lease") {
			t.Fatalf("got %v, want the memory lease refusal", err)
		}
		if got, want := f.log.list(), []string{"sign-in lock", "sign-in renew", "sign-in release"}; !slices.Equal(got, want) {
			t.Fatalf("got %q, want %q", got, want)
		}
		f.assertSignIn(t, storedSignIn, 0, 1)
		f.assertCleaned(t)
	})
}

func TestASignInRunNeedsAStoredSignIn(t *testing.T) {
	for _, test := range []struct{ name, stored string }{
		{"empty store", ""},
		{"API key", `{"OPENAI_API_KEY":"test-key"}`},
		{"not JSON", "{"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newSignInFixture(t, test.stored)
			marker := filepath.Join(t.TempDir(), "started")
			_, err := f.run(t.Context(), `printf started >"`+marker+`"`, io.Discard)
			if err == nil || !strings.Contains(err.Error(), "sign-in") {
				t.Fatalf("got %v, want the missing sign-in refused", err)
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("Codex started without a sign-in")
			}
			if got, want := f.log.list(), []string{"sign-in lock", "sign-in renew", "sign-in release"}; !slices.Equal(got, want) {
				t.Fatalf("got %q, want %q", got, want)
			}
			f.assertCleaned(t)
		})
	}
}

func TestASignInRunNeedsItsHomeAndStore(t *testing.T) {
	for _, test := range []struct {
		name string
		args func(f *signInFixture) []string
		home string
	}{
		{"no CODEX_HOME", func(f *signInFixture) []string {
			return []string{"--codex-stdio", "--sign-in", f.signIn.url, "true"}
		}, ""},
		{"relative CODEX_HOME", func(f *signInFixture) []string {
			return []string{"--codex-stdio", "--sign-in", f.signIn.url, "true"}
		}, "codex"},
		{"no store", func(*signInFixture) []string { return []string{"--codex-stdio", "--sign-in"} }, "/codex"},
		{"no command", func(f *signInFixture) []string { return []string{"--codex-stdio", "--sign-in", f.signIn.url} }, "/codex"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newSignInFixture(t, storedSignIn)
			t.Setenv("CODEX_HOME", test.home)
			if err := run(t.Context(), f.memory.url, test.args(f), nil, io.Discard, io.Discard); err == nil {
				t.Fatal("want the run refused")
			}
			if got := f.log.list(); len(got) != 0 {
				t.Fatalf("got %q, want no lease taken", got)
			}
		})
	}
}

// A run's command can leave links where lane-state writes; it replaces them
// rather than writing through them, and never saves what a link points at.
func TestTheSignInNeverFollowsALink(t *testing.T) {
	f := newSignInFixture(t, storedSignIn)
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("untouched"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, link := range []string{filepath.Join(f.home, "auth.json"), f.requirements} {
		if err := os.Symlink(outside, link); err != nil {
			t.Fatal(err)
		}
	}
	script := `test ! -L "$CODEX_HOME/auth.json" && test ! -L "$TEST_REQUIREMENTS"
		ln -sf '` + outside + `' "$CODEX_HOME/auth.json"
	` + emitNativeCompletion
	if err := os.WriteFile(outside, []byte(refreshedSignIn), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := f.run(t.Context(), script, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "read the refreshed sign-in") {
		t.Fatalf("got %v, want the linked sign-in refused", err)
	}
	if data, err := os.ReadFile(outside); err != nil || string(data) != refreshedSignIn {
		t.Fatalf("the link's target changed: %v", err)
	}
	f.assertSignIn(t, storedSignIn, 0, 1)
	f.assertCleaned(t)
}

// An API run must not inherit a plan run's requirements, which would turn its
// provider into the plan's.
func TestACodexRunWithoutASignInRemovesTheRequirements(t *testing.T) {
	f := newSignInFixture(t, "")
	if err := os.WriteFile(f.requirements, []byte(signInRequirements), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"--codex-stdio", "sh", "-ec", `test ! -e "$TEST_REQUIREMENTS"` + "\n" + emitNativeCompletion}
	var output bytes.Buffer
	if err := run(t.Context(), f.memory.url, args, strings.NewReader(nativeStart), &output, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), rootCompleted) {
		t.Fatal("the API run's success was lost")
	}
	f.assertCleaned(t)
	if got, want := f.log.list(), []string{"memory lock", "memory renew", "memory release"}; !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// Claude runs never touch Codex's files.
func TestAClaudeRunLeavesCodexFilesAlone(t *testing.T) {
	f := newSignInFixture(t, storedSignIn)
	auth := filepath.Join(f.home, "auth.json")
	for _, path := range []string{f.requirements, auth} {
		if err := os.WriteFile(path, []byte("kept"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	script := `printf '%s\n' '{"type":"result","subtype":"success"}'`
	if err := run(t.Context(), f.memory.url, []string{"sh", "-ec", script}, nil, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{f.requirements, auth} {
		if data, err := os.ReadFile(path); err != nil || string(data) != "kept" {
			t.Fatalf("%s changed: %v", filepath.Base(path), err)
		}
	}
	if got, want := f.log.list(), []string{"memory lock", "memory renew", "memory release"}; !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}
