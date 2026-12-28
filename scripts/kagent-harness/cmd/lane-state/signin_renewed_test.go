package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const halfSignIn = `printf '%s' '{"tokens":{"id_token":"new-id","acc' >"$CODEX_HOME/auth.json"` + "\n"

// goOn makes a script wait until the test lets it, ten seconds at most.
const goOn = `
	tries=0
	while ! test -e "$TEST_GO_ON"; do
		tries=$((tries + 1))
		test "$tries" -lt 200
		sleep 0.05
	done
`

// startSignInRun runs script with a check of the sign-in every few milliseconds.
// letGo ends the script's goOn, and wait returns the run's error.
func (f *signInFixture) startSignInRun(t *testing.T, script string, stderr io.Writer) (letGo func(), wait func() error) {
	t.Helper()
	check := signInCheck
	signInCheck = 10 * time.Millisecond
	t.Cleanup(func() { signInCheck = check })
	f.signIn.timedWrites = true
	mark := filepath.Join(t.TempDir(), "go-on")
	t.Setenv("TEST_GO_ON", mark)
	done := make(chan error, 1)
	go func() {
		output, err := f.run(t.Context(), script, stderr)
		if err == nil && !strings.Contains(output, rootCompleted) {
			err = errors.New("the run reported no success")
		}
		done <- err
	}()
	letGo = func() {
		if err := os.WriteFile(mark, nil, 0600); err != nil {
			t.Error(err)
		}
	}
	return letGo, func() error { return <-done }
}

func (f *signInFixture) stored() (string, int) {
	f.signIn.mu.Lock()
	defer f.signIn.mu.Unlock()
	return string(f.signIn.archive), f.signIn.writes
}

func eventually(t *testing.T, what string, met func() bool) {
	t.Helper()
	for end := time.Now().Add(8 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if met() {
			return
		}
	}
	t.Errorf("waited in vain until %s", what)
}

// A run can be killed at any moment after Codex spent the stored refresh token,
// so the new sign-in is in the store long before the run ends.
func TestARenewedSignInIsSavedWhileTheRunGoesOn(t *testing.T) {
	f := newSignInFixture(t, storedSignIn)
	letGo, wait := f.startSignInRun(t, refreshSignIn+goOn+emitNativeCompletion, io.Discard)
	eventually(t, "the store has the renewed sign-in", func() bool {
		stored, _ := f.stored()
		return stored == refreshedSignIn
	})
	letGo()
	if err := wait(); err != nil {
		t.Fatal(err)
	}
	f.assertSignIn(t, refreshedSignIn, 1, 1)
	f.assertCleaned(t)
}

// Codex writes the file in place, so a check can find half of it.
func TestAHalfWrittenSignInIsNotSaved(t *testing.T) {
	f := newSignInFixture(t, storedSignIn)
	half := filepath.Join(t.TempDir(), "half")
	t.Setenv("TEST_HALF", half)
	letGo, wait := f.startSignInRun(t, halfSignIn+`: >"$TEST_HALF"`+goOn+refreshSignIn+emitNativeCompletion, io.Discard)
	eventually(t, "the file is half written", func() bool {
		_, err := os.Stat(half)
		return err == nil
	})
	time.Sleep(20 * signInCheck)
	if stored, writes := f.stored(); stored != storedSignIn || writes != 0 {
		t.Errorf("writes=%d, want the stored sign-in left alone", writes)
	}
	letGo()
	if err := wait(); err != nil {
		t.Fatal(err)
	}
	f.assertSignIn(t, refreshedSignIn, 1, 1)
}

// repairOnNotice lets the store take writes again once a failed one is reported.
type repairOnNotice struct {
	mu     sync.Mutex
	text   bytes.Buffer
	repair func()
}

func (w *repairOnNotice) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.text.Write(p)
	if bytes.Contains(p, []byte("could not be saved yet")) {
		w.repair()
	}
	return len(p), nil
}

// A store that is away for a moment costs neither the run nor the sign-in.
func TestAFailedSaveOfARenewedSignInIsTriedAgain(t *testing.T) {
	f := newSignInFixture(t, storedSignIn)
	f.signIn.failWrite = true
	notice := &repairOnNotice{repair: func() {
		time.AfterFunc(10*signInCheck, func() {
			f.signIn.mu.Lock()
			f.signIn.failWrite = false
			f.signIn.mu.Unlock()
		})
	}}
	letGo, wait := f.startSignInRun(t, refreshSignIn+goOn+emitNativeCompletion, notice)
	eventually(t, "the store has the renewed sign-in", func() bool {
		stored, _ := f.stored()
		return stored == refreshedSignIn
	})
	letGo()
	if err := wait(); err != nil {
		t.Fatal(err)
	}
	f.assertSignIn(t, refreshedSignIn, 1, 1)
	notice.mu.Lock()
	defer notice.mu.Unlock()
	if said := strings.Count(notice.text.String(), "could not be saved yet"); said != 1 {
		t.Errorf("the failure is reported %d times, want once", said)
	}
	if strings.Contains(notice.text.String(), "new-refresh") {
		t.Error("the notice shows the sign-in's contents")
	}
}

// A run with a copy has given the lease back, so it never saves one.
func TestACopyIsNotSavedWhileTheRunGoesOn(t *testing.T) {
	t.Setenv(signInShareVariable, "5h")
	stored := lastingSignIn(time.Now().Add(48 * time.Hour))
	f := newSignInFixture(t, stored)
	script := refreshSignIn + "sleep 0.3\n" + emitNativeCompletion
	_, wait := f.startSignInRun(t, script, io.Discard)
	if err := wait(); err != nil {
		t.Fatal(err)
	}
	f.assertSignIn(t, stored, 0, 1)
}
