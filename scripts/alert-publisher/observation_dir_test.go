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

func TestObservationDirectoryRefusesOnlyTheBadSlot(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	valid := observation{Route: "cnpg-backup", State: "firing", ObservedAt: now, Complete: true}
	degraded := observation{Route: "cnpg-degraded", State: "firing", ObservedAt: now, Complete: true}
	raw := func(name, body string) func(*testing.T, string) {
		return func(t *testing.T, dir string) {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0400); err != nil {
				t.Fatal(err)
			}
		}
	}
	at := func(e observation, observedAt time.Time) observation {
		e.ObservedAt = observedAt
		return e
	}
	for _, test := range []struct {
		name  string
		slot  string // what the log must name instead of the contents
		setup func(*testing.T, string)
	}{
		{name: "subdirectory", slot: "cnpg-degraded.json", setup: func(t *testing.T, dir string) {
			if err := os.Mkdir(filepath.Join(dir, "cnpg-degraded.json"), 0700); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "symlink", slot: "cnpg-degraded.json", setup: func(t *testing.T, dir string) {
			writeObservationFile(t, filepath.Dir(dir), "outside.json", degraded)
			if err := os.Symlink(filepath.Join(filepath.Dir(dir), "outside.json"), filepath.Join(dir, "cnpg-degraded.json")); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "named pipe", slot: "cnpg-degraded.json", setup: func(t *testing.T, dir string) {
			if err := syscall.Mkfifo(filepath.Join(dir, "cnpg-degraded.json"), 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "unexpected name", slot: "notes.txt", setup: raw("notes.txt", "content-canary")},
		{name: "temporary file", slot: ".cnpg-degraded.json.tmp", setup: raw(".cnpg-degraded.json.tmp", "content-canary")},
		{name: "unknown route", slot: "unknown-route.json", setup: func(t *testing.T, dir string) {
			writeObservationFile(t, dir, "unknown-route.json", observation{Route: "content-canary", State: "firing", ObservedAt: now})
		}},
		{name: "unprintable name", slot: "an entry with an unprintable name", setup: raw("cnpg\ndegraded.json", "content-canary")},
		{name: "invalid contents", slot: "cnpg-degraded.json", setup: raw("cnpg-degraded.json", `{"route":"cnpg-degraded","state":"content-canary"}`)},
		{name: "duplicate route", slot: "cnpg-degraded.json", setup: func(t *testing.T, dir string) {
			writeObservationFile(t, dir, "cnpg-degraded.json", at(valid, now.Add(-time.Minute)))
		}},
		{name: "healthy without complete", slot: "cnpg-degraded.json", setup: func(t *testing.T, dir string) {
			writeObservationFile(t, dir, "cnpg-degraded.json", observation{Route: "cnpg-degraded", State: "healthy", ObservedAt: now})
		}},
		{name: "stale", slot: "cnpg-degraded", setup: func(t *testing.T, dir string) {
			writeObservationFile(t, dir, "cnpg-degraded.json", at(degraded, now.Add(-8*24*time.Hour)))
		}},
		{name: "future", slot: "cnpg-degraded", setup: func(t *testing.T, dir string) {
			writeObservationFile(t, dir, "cnpg-degraded.json", at(degraded, now.Add(time.Hour)))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "ready")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			writeObservationFile(t, dir, "cnpg-backup.json", valid)
			test.setup(t, dir)
			api := &fakeGitHub{}
			code, output, called := directoryCommand(t, root, dir, api)
			if code != 2 || !called || !strings.Contains(output, test.slot) || strings.Contains(output, "content-canary") {
				t.Fatalf("code=%d called=%v output=%q", code, called, output)
			}
			if len(api.issues) != 1 || !strings.Contains(api.issues[0].Body, routes["cnpg-backup"]) {
				t.Fatal("a refused slot held back the valid firing route")
			}
			s, err := readJournal(filepath.Join(root, "state"))
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := s.Routes["cnpg-degraded"]; ok || s.Routes["cnpg-backup"].State != "firing" || len(s.Pending) != 0 {
				t.Fatal("the refused slot was recorded or the valid route was not")
			}
		})
	}
}

func TestRefusedObservationDirectoryStillDrainsPersistedWork(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "ready")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	writeObservationFile(t, dir, "cnpg-backup.json", observation{Route: "cnpg-backup", State: "firing", ObservedAt: now, Complete: true})
	api := &fakeGitHub{fail: &retryError{after: now.Add(-time.Minute)}}
	if code, output, _ := directoryCommand(t, root, dir, api); code != 3 || len(api.issues) != 0 {
		t.Fatalf("the deferred write was not left pending: code=%d output=%q", code, output)
	}
	for i := range maxObservations + 1 {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%02d.json", i)), []byte("content-canary"), 0400); err != nil {
			t.Fatal(err)
		}
	}
	api.fail = nil
	code, output, called := directoryCommand(t, root, dir, api)
	if code != 2 || !called || !strings.Contains(output, "directory was refused") || strings.Contains(output, "content-canary") {
		t.Fatalf("code=%d called=%v output=%q", code, called, output)
	}
	s, err := readJournal(filepath.Join(root, "state"))
	if err != nil {
		t.Fatal(err)
	}
	if len(api.issues) != 1 || len(s.Pending) != 0 {
		t.Fatal("a refused directory held back persisted work")
	}
}

func TestInvalidObservationDirectoryInvocationReadsNoCredential(t *testing.T) {
	for _, test := range []struct {
		name string
		dir  func(root string) string
		args []string
	}{
		{name: "with observation file", args: []string{"--observation-file", "/private-canary.json"}},
		{name: "with drain", args: []string{"--drain"}},
		{name: "relative", dir: func(string) string { return "relative" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "ready")
			if test.dir != nil {
				dir = test.dir(root)
			}
			code, output, called := directoryCommand(t, root, dir, &fakeGitHub{}, test.args...)
			if code != 2 || called || strings.Contains(output, "private-canary") {
				t.Fatalf("code=%d called=%v output=%q", code, called, output)
			}
			if _, err := os.Stat(filepath.Join(root, "state")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("an invalid invocation reached the journal")
			}
		})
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

func TestBatchRefusesOnlyTheInvalidRoutes(t *testing.T) {
	dir := t.TempDir()
	api := &fakeGitHub{}
	p := engine(t, dir, api)
	first := eventAt("firing", 0)
	second := eventAt("firing", 1)
	second.Route = "flux-reconciliation"
	future := eventAt("firing", 60)
	future.Route = "kubescape-runtime"
	twice := eventAt("firing", 2)
	twice.Route = "crossplane-sync"
	again := eventAt("healthy", 3)
	again.Route = "crossplane-sync"
	err := p.runAll(context.Background(), []observation{first, second, future, twice, again})
	var refused *refusal
	if !errors.Is(err, errInput) || !errors.As(err, &refused) || strings.Join(refused.routes, " ") != "crossplane-sync kubescape-runtime" {
		t.Fatal("out-of-range and duplicated observations were not refused by route", err)
	}
	s, err := readJournal(p.dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(api.issues) != 2 || len(s.Routes) != 2 || s.Routes["cnpg-degraded"].State != "firing" || s.Routes["flux-reconciliation"].State != "firing" {
		t.Fatal("independent routes did not get independent incidents beside the refused ones")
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
	// The receipt and pending bounds are sized from maxRoutes, a constant that
	// a map length cannot be. Adding a route must update it.
	if len(routes) != maxRoutes {
		t.Fatalf("maxRoutes is %d but there are %d routes", maxRoutes, len(routes))
	}
	if maxRoutes*maxRoutePending > maxPending || maxRouteAttempts >= maxDailyAttempts {
		t.Fatal("route shares do not fit the journal bounds")
	}
}

func TestFullJournalFitsTheStorageBound(t *testing.T) {
	stamp := time.Date(2026, 12, 31, 23, 59, 59, 999999999, time.UTC)
	id := strings.Repeat("f", 32)
	s := journal{Version: 1, Routes: map[string]routeState{}, AttemptDay: "2026-12-31", AttemptCount: maxDailyAttempts}
	longest := ""
	budget := maxDailyAttempts
	for route := range routes {
		attempts := min(budget, maxRouteAttempts)
		budget -= attempts
		s.Routes[route] = routeState{ObservedAt: stamp, State: "unknown", Episode: id, Issue: 999999999, Attempts: attempts, Shown: "unknown"}
		if len(route) > len(longest) {
			longest = route
		}
	}
	// Nine UTC days of writes plus one earlier write per route: see
	// TestNineUTCDaysOfWritesNeverOverflowReceipts for the schedule.
	if maxReceipts < 9*maxDailyAttempts+len(routes) {
		t.Fatal("the receipt bound is below its rolling window")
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

// A route that used its own share must not make the whole publisher look down.
func TestUsedShareSucceedsAndNamesTheRoute(t *testing.T) {
	root := t.TempDir()
	observations := filepath.Join(root, "observations")
	if err := os.Mkdir(observations, 0700); err != nil {
		t.Fatal(err)
	}
	api := &fakeGitHub{}
	start := time.Now().UTC().Add(-time.Hour)
	for i := range maxRouteAttempts {
		e := observation{Route: "cnpg-degraded", State: "firing", ObservedAt: start.Add(time.Duration(i) * time.Minute), Complete: true}
		if i%2 == 1 {
			e.State = "healthy"
		}
		if err := os.Remove(filepath.Join(observations, "cnpg-degraded.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		writeObservationFile(t, observations, "cnpg-degraded.json", e)
		code, output, _ := directoryCommand(t, root, observations, api)
		if code != 0 {
			t.Fatalf("exit %d: %s", code, output)
		}
		if waiting := strings.Contains(output, "next UTC day: cnpg-degraded"); waiting != (i == maxRouteAttempts-1) {
			t.Fatalf("invocation %d reported %q", i, output)
		}
	}
}
