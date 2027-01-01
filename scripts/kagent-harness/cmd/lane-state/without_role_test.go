package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestResolveAnAgentWithoutARole(t *testing.T) {
	const (
		store  = "http://engineer-store:8080"
		signIn = "http://openai-sign-in:8080"
		role   = `{"agent":"agents/engineer","role":"agentic-engineer","origin":"` + store + `","signIn":"` + signIn + `"}`
		plain  = `{"agent":"agents/plain","signIn":"` + signIn + `"}`
	)
	bound := func(count int, format string) string {
		var all []string
		for i := range count {
			all = append(all, fmt.Sprintf(format, i))
		}
		return strings.Join(all, ",")
	}
	fourRoles := bound(maxRoleStoreBindings, `{"agent":"agents/engineer%d","role":"agentic-engineer","origin":"`+store+`"}`)
	fivePlain := bound(maxBindingsWithoutRole, `{"agent":"agents/plain-%d","signIn":"`+signIn+`"}`)
	for name, test := range map[string]struct{ agent, bindings, want string }{
		"without a role":                {"plain", role + "," + plain, "- - " + signIn},
		"the role beside it is as ever": {"engineer", role + "," + plain, "agentic-engineer " + store + " " + signIn},
		"alone":                         {"plain", plain, "- - " + signIn},
		"beside every role":             {"plain", fourRoles + "," + plain, "- - " + signIn},
		"as many as fit":                {"plain-4", fourRoles + "," + fivePlain, "- - " + signIn},
		"not bound":                     {"other", role + "," + plain, ""},
		"a forgotten role":              {"plain", `{"agent":"agents/plain","origin":"` + store + `","signIn":"` + signIn + `"}`, ""},
		"an empty role":                 {"plain", `{"agent":"agents/plain","role":"","signIn":"` + signIn + `"}`, ""},
		"a null role":                   {"plain", `{"agent":"agents/plain","role":null,"signIn":"` + signIn + `"}`, ""},
		"an empty role in capitals":     {"plain", `{"agent":"agents/plain","Role":"","signIn":"` + signIn + `"}`, ""},
		"no sign-in":                    {"plain", `{"agent":"agents/plain"}`, ""},
		"a role without its store":      {"plain", `{"agent":"agents/plain","role":"agentic-engineer","signIn":"` + signIn + `"}`, ""},
		"another role":                  {"plain", `{"agent":"agents/plain","role":"-","origin":"` + store + `"}`, ""},
		"twice":                         {"plain", plain + "," + plain, ""},
		"a sign-in with a path":         {"plain", strings.Replace(plain, ":8080", ":8080/x", 1), ""},
		"a role's store as the sign-in": {"plain", role + "," + strings.Replace(plain, signIn, store, 1), ""},
		"too many":                      {"plain", fivePlain + "," + plain, ""},
		"too many with a role":          {"plain", fourRoles + "," + role + "," + plain, ""},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := resolveRoleStore("gen_ai.main_agent.id=agents/"+test.agent, "["+test.bindings+"]")
			if test.want == "" {
				if err == nil {
					t.Fatalf("got %+v, want the bindings rejected", got)
				}
				return
			}
			if err != nil || resolvedBinding(got) != test.want {
				t.Fatalf("got %q (%v), want %q", resolvedBinding(got), err, test.want)
			}
		})
	}
}

func TestARunWithoutARoleHoldsOnlyTheSignIn(t *testing.T) {
	recording(t)
	for name, test := range map[string]struct {
		script, saved string
		completed     bool
	}{
		"completed": {refreshSignIn + emitNativeCompletion, refreshedSignIn, true},
		"failed turn": {refreshSignIn + strings.Replace(emitNativeCompletion, `"turn":{"id":"main","status":"completed"}`,
			`"turn":{"id":"main","status":"failed"}`, 1), refreshedSignIn, false},
		"no turn": {refreshSignIn + "exit 1", refreshedSignIn, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSignInFixture(t, storedSignIn)
			var output bytes.Buffer
			script := `test -z "${LANE_MEMORY_DIR+x}"` + "\n" + `test -s "$CODEX_HOME/auth.json"` + "\n" + test.script
			err := runWithoutRole(t.Context(), f.signIn.url, []string{"sh", "-ec", script}, strings.NewReader(nativeStart), &output, io.Discard)
			if got := err == nil && strings.Contains(output.String(), rootCompleted); got != test.completed {
				t.Fatalf("completion reported: %v (%v)", got, err)
			}
			if name == "failed turn" && !strings.Contains(output.String(), `"status":"failed"`) {
				t.Error("the failed turn was not passed on")
			}
			f.assertSignIn(t, test.saved, 1, 1)
			f.assertCleaned(t)
			if got, want := f.log.list(), []string{"sign-in lock", "sign-in renew", "sign-in save", "sign-in release"}; !slices.Equal(got, want) {
				t.Errorf("got %q, want %q", got, want)
			}
			if files := f.memory.runFiles(t); len(files) != 0 {
				t.Errorf("the run left a record in a role's store: %v", files)
			}
		})
	}
}

func TestARunWithoutARoleReportsSuccessOnlyWithItsSignInSaved(t *testing.T) {
	f := newSignInFixture(t, storedSignIn)
	f.signIn.failWrite = true
	var output bytes.Buffer
	err := runWithoutRole(t.Context(), f.signIn.url, []string{"sh", "-ec", refreshSignIn + emitNativeCompletion}, strings.NewReader(nativeStart), &output, io.Discard)
	if err == nil || strings.Contains(output.String(), rootCompleted) {
		t.Fatalf("success was reported with the sign-in lost: %v", err)
	}
}

func TestARunWithoutARoleNeedsItsSignInAndACommand(t *testing.T) {
	f := newSignInFixture(t, "")
	for name, start := range map[string]func(context.Context) error{
		"no sign-in": func(ctx context.Context) error {
			return runWithoutRole(ctx, f.signIn.url, []string{"sh", "-ec", emitNativeCompletion}, strings.NewReader(nativeStart), io.Discard, io.Discard)
		},
		"no command": func(ctx context.Context) error {
			return runWithoutRole(ctx, f.signIn.url, nil, nil, io.Discard, io.Discard)
		},
	} {
		if err := start(t.Context()); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestTheSignInIsRenewedThroughARunWithoutARole(t *testing.T) {
	shortRenewal(t)
	f := newSignInFixture(t, storedSignIn)
	var output bytes.Buffer
	err := runWithoutRole(t.Context(), f.signIn.url, []string{"sh", "-ec", "sleep 0.5\n" + emitNativeCompletion}, strings.NewReader(nativeStart), &output, io.Discard)
	if err != nil || !strings.Contains(output.String(), rootCompleted) {
		t.Fatalf("the run did not complete: %v", err)
	}
	renewals := 0
	for _, event := range f.log.list() {
		if event == "sign-in renew" {
			renewals++
		}
	}
	// The first belongs to taking the lease.
	if renewals < 3 {
		t.Fatalf("got %q, want the sign-in renewed during the run", f.log.list())
	}
}

// A run that lost its sign-in could not save one Codex refreshed.
func TestALostSignInStopsARunWithoutARole(t *testing.T) {
	shortRenewal(t)
	f := newSignInFixture(t, storedSignIn)
	go func() {
		time.Sleep(100 * time.Millisecond)
		f.signIn.mu.Lock()
		f.signIn.locked = false
		f.signIn.mu.Unlock()
	}()
	done := make(chan error, 1)
	var output bytes.Buffer
	go func() {
		done <- runWithoutRole(t.Context(), f.signIn.url, []string{"sh", "-ec", "exec sleep 20"}, strings.NewReader(nativeStart), &output, io.Discard)
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "keep the sign-in lease") || strings.Contains(output.String(), rootCompleted) {
			t.Fatalf("got %v, want the lost sign-in reported", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the run went on after it lost its sign-in")
	}
	f.assertCleaned(t)
}
