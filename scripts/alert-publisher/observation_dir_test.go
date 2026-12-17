package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func writeObservationFile(t *testing.T, dir, name string, e observation) {
	t.Helper()
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), b, 0400); err != nil {
		t.Fatal(err)
	}
}

func directoryCommand(t *testing.T, root string, observations string, api githubAPI, extra ...string) (int, string, bool) {
	t.Helper()
	token := filepath.Join(root, "token")
	if _, err := os.Stat(token); errors.Is(err, os.ErrNotExist) {
		if err = os.WriteFile(token, []byte(fixtureInstallationToken), 0400); err != nil {
			t.Fatal(err)
		}
	}
	args := append([]string{"--enabled", "--state-dir", filepath.Join(root, "state"), "--token-file", token, "--observation-dir", observations}, extra...)
	var output bytes.Buffer
	called := false
	code := command(args, forbiddenReader{}, &output, func(string) (githubAPI, error) {
		called = true
		return api, nil
	})
	return code, output.String(), called
}

func TestObservationDirectoryRecordsEveryRouteInOneInvocation(t *testing.T) {
	root := t.TempDir()
	observations := filepath.Join(root, "ready")
	if err := os.Mkdir(observations, 0700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second).Add(-15 * time.Minute)
	writeObservationFile(t, observations, "mail-drift-check.json", observation{Route: "mail-drift-check", State: "firing", ObservedAt: now, Complete: true})
	writeObservationFile(t, observations, "flux-reconciliation.json", observation{Route: "flux-reconciliation", State: "firing", ObservedAt: now, Complete: true})
	writeObservationFile(t, observations, "velero-backup-result.json", observation{Route: "velero-backup-result", State: "healthy", ObservedAt: now, Complete: true})
	api := &fakeGitHub{}
	code, output, called := directoryCommand(t, root, observations, api)
	if code != 0 || !called {
		t.Fatalf("code=%d output=%q", code, output)
	}
	if len(api.issues) != 2 || len(api.comments) != 0 {
		t.Fatalf("want one issue per firing route, got %d issues and %d comments", len(api.issues), len(api.comments))
	}
	titles := map[string]bool{}
	for _, issue := range api.issues {
		for route, title := range routes {
			if strings.Contains(issue.Body, title+".") {
				titles[route] = true
			}
		}
	}
	if !titles["mail-drift-check"] || !titles["flux-reconciliation"] || titles["velero-backup-result"] {
		t.Fatalf("issues were not published for exactly the firing routes: %v", titles)
	}
	s, err := readJournal(filepath.Join(root, "state"))
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Routes) != 3 || s.Routes["velero-backup-result"].State != "healthy" || len(s.Pending) != 0 {
		t.Fatal("the healthy route was not recorded alongside the firing routes")
	}

	// The next cycle repeats the same states: no new writes.
	later := now.Add(15 * time.Minute) // the present: future observations are refused
	for _, e := range []observation{
		{Route: "mail-drift-check", State: "firing", ObservedAt: later, Complete: true},
		{Route: "flux-reconciliation", State: "firing", ObservedAt: later, Complete: true},
		{Route: "velero-backup-result", State: "healthy", ObservedAt: later, Complete: true},
	} {
		if err := os.Remove(filepath.Join(observations, e.Route+".json")); err != nil {
			t.Fatal(err)
		}
		writeObservationFile(t, observations, e.Route+".json", e)
	}
	if code, output, _ = directoryCommand(t, root, observations, api); code != 0 || api.writes != 2 {
		t.Fatalf("repeated observations created duplicate writes: code=%d writes=%d output=%q", code, api.writes, output)
	}
}

func TestObservationDirectoryRefusesUnsafeEntriesBeforeCredentials(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	valid := observation{Route: "cnpg-degraded", State: "firing", ObservedAt: now, Complete: true}
	for _, test := range []struct {
		name  string
		setup func(t *testing.T, dir string)
		extra []string
	}{
		{name: "subdirectory", setup: func(t *testing.T, dir string) {
			if err := os.Mkdir(filepath.Join(dir, "private-canary.json"), 0700); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "symlink", setup: func(t *testing.T, dir string) {
			writeObservationFile(t, filepath.Dir(dir), "outside.json", valid)
			if err := os.Symlink(filepath.Join(filepath.Dir(dir), "outside.json"), filepath.Join(dir, "cnpg-degraded.json")); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "named pipe", setup: func(t *testing.T, dir string) {
			if err := syscall.Mkfifo(filepath.Join(dir, "cnpg-degraded.json"), 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "unexpected name", setup: func(t *testing.T, dir string) {
			writeObservationFile(t, dir, "private-canary.txt", valid)
		}},
		{name: "duplicate route", setup: func(t *testing.T, dir string) {
			writeObservationFile(t, dir, "a.json", valid)
			writeObservationFile(t, dir, "b.json", valid)
		}},
		{name: "unknown route", setup: func(t *testing.T, dir string) {
			writeObservationFile(t, dir, "a.json", observation{Route: "private-canary", State: "firing", ObservedAt: now})
		}},
		{name: "too many", setup: func(t *testing.T, dir string) {
			for i := range maxObservations + 1 {
				if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%02d.json", i)), []byte("{}"), 0400); err != nil {
					t.Fatal(err)
				}
			}
		}},
		{name: "with observation file", extra: []string{"--observation-file", "/private-canary.json"}},
		{name: "with drain", extra: []string{"--drain"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "ready")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if test.setup != nil {
				test.setup(t, dir)
			}
			code, output, called := directoryCommand(t, root, dir, &fakeGitHub{}, test.extra...)
			if code != 2 || called || strings.Contains(output, "private-canary") {
				t.Fatalf("code=%d called=%v output=%q", code, called, output)
			}
			if _, err := os.Stat(filepath.Join(root, "state")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("a refused observation set reached the journal")
			}
		})
	}
	root := t.TempDir()
	if code, _, called := directoryCommand(t, root, "relative", &fakeGitHub{}); code != 2 || called {
		t.Fatal("a relative observation directory was accepted")
	}
}

func TestEmptyObservationDirectoryOnlyDrainsPersistedWork(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "ready")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	api := &fakeGitHub{}
	if code, output, _ := directoryCommand(t, root, dir, api); code != 0 || api.writes != 0 {
		t.Fatalf("code=%d writes=%d output=%q", code, api.writes, output)
	}
}

func TestBatchRefusalAcknowledgesNoObservation(t *testing.T) {
	dir := t.TempDir()
	api := &fakeGitHub{}
	p := engine(t, dir, api)
	first := eventAt("firing", 0)
	second := eventAt("firing", 1)
	second.Route = "flux-reconciliation"
	future := eventAt("firing", 60)
	future.Route = "kubescape-runtime"
	if err := p.runAll(context.Background(), []observation{first, second, future}); !errors.Is(err, errInput) {
		t.Fatal("an out-of-range observation was accepted", err)
	}
	if _, err := os.Stat(filepath.Join(p.dir, "state.json")); !errors.Is(err, os.ErrNotExist) || api.writes != 0 {
		t.Fatal("a refused batch acknowledged part of its observations")
	}
	if err := p.runAll(context.Background(), []observation{first, second}); err != nil {
		t.Fatal(err)
	}
	if len(api.issues) != 2 {
		t.Fatal("independent routes did not get independent incidents")
	}
}

func TestRouteVocabularyIsFixedAndPublic(t *testing.T) {
	if _, ok := routes["platform-alert"]; !ok {
		t.Fatal("signals without a reviewed route need the platform fallback")
	}
	for route, title := range routes {
		if title == "" || strings.HasSuffix(title, ".") || strings.ContainsAny(title, "@/:<>`{}") {
			t.Fatalf("route %s has an unsafe or malformed public title", route)
		}
		if len(route) > 64 || strings.Trim(route, "abcdefghijklmnopqrstuvwxyz-") != "" {
			t.Fatalf("route name %q is not a fixed identifier", route)
		}
	}
	if len(routes) > maxObservations {
		t.Fatal("one invocation cannot observe every route")
	}
}

func TestFullJournalFitsTheStorageBound(t *testing.T) {
	stamp := time.Date(2026, 12, 31, 23, 59, 59, 999999999, time.UTC)
	id := strings.Repeat("f", 32)
	s := journal{Version: 1, Routes: map[string]routeState{}, AttemptDay: "2026-12-31", AttemptCount: maxDailyAttempts}
	longest := ""
	for route := range routes {
		s.Routes[route] = routeState{ObservedAt: stamp, State: "unknown", Episode: id, Issue: 999999999}
		if len(route) > len(longest) {
			longest = route
		}
	}
	for i := range maxPending {
		s.Pending = append(s.Pending, operation{ID: fmt.Sprintf("%032x", maxReceipts+i), Episode: id, Route: longest, State: "unknown", CreatedAt: stamp, Issue: 999999999, Sent: true, Attempts: 6, RetryAt: stamp})
	}
	for i := range maxReceipts {
		s.Receipts = append(s.Receipts, deliveryReceipt{Operation: fmt.Sprintf("%032x", i), Issue: 999999999, Comment: 999999999999, VerifiedAt: stamp})
	}
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > 128*1024 {
		t.Fatalf("a journal at every bound is %d bytes, over the 128 KiB storage bound", len(b))
	}
	if _, err := decodeJournal(b); err != nil {
		t.Fatal("a journal at every bound was refused", err)
	}
}
