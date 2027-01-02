package main

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

// memoryJournal applies the storage bound and validation of every backend
// without disk writes, so long schedules stay fast.
type memoryJournal struct{ raw []byte }
type memorySession struct{ store *memoryJournal }

func (m *memoryJournal) Open(context.Context) (journalSession, error) { return memorySession{m}, nil }
func (s memorySession) Read(context.Context) (journal, error) {
	if s.store.raw == nil {
		return journal{Version: 1, Routes: map[string]routeState{}}, nil
	}
	return decodeJournal(s.store.raw)
}
func (s memorySession) Save(_ context.Context, v journal) error {
	b, err := json.Marshal(v)
	if err != nil || len(b) > 128*1024 {
		return errStore
	}
	if _, err = decodeJournal(b); err != nil {
		return errStore
	}
	s.store.raw = b
	return nil
}
func (s memorySession) Close() {}

// flapper produces alternating transitions, so every event is one write.
type flapper struct {
	fired map[string]bool
	tick  int
}

func (f *flapper) next(clock time.Time, names ...string) []observation {
	f.tick++
	var events []observation
	for _, name := range names {
		state := "firing"
		if f.fired[name] {
			state = "healthy"
		}
		f.fired[name] = !f.fired[name]
		events = append(events, observation{Route: name, State: state, ObservedAt: clock.Add(-time.Hour + time.Duration(f.tick)*time.Second), Complete: true})
	}
	return events
}

// Writes at the same time each UTC day put nine days of the write budget
// inside one rolling eight-day receipt window. Only a day on which every route
// writes can spend the whole budget.
func TestNineUTCDaysOfWritesNeverOverflowReceipts(t *testing.T) {
	start := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	clock := start
	store := &memoryJournal{}
	api := &fakeGitHub{}
	p := &publisher{api: api, store: store, now: func() time.Time { return clock }}
	all := slices.Sorted(maps.Keys(routes))
	recurring := all[0]
	const days = 10
	for day := range days {
		clock = start.AddDate(0, 0, day)
		flap := &flapper{fired: map[string]bool{}}
		for name, state := range journalOf(t, store).Routes {
			flap.fired[name] = state.State == "firing"
		}
		if err := p.runAll(context.Background(), flap.next(clock, all...)); err != nil {
			t.Fatalf("day %d first writes: %v", day, err)
		}
		left := ordinaryDailyAttempts - len(all)
		if journalOf(t, store).Routes[recurring].Shown != "healthy" {
			if err := p.runAll(context.Background(), flap.next(clock, recurring)); err != nil {
				t.Fatalf("day %d recovery: %v", day, err)
			}
			left--
		}
		for left > 0 {
			names := all[1 : 1+min(left, 5)]
			if err := p.runAll(context.Background(), flap.next(clock, names...)); err != nil {
				t.Fatalf("day %d repeats: %v", day, err)
			}
			left -= len(names)
		}
		if err := p.runAll(context.Background(), flap.next(clock, recurring)); err != nil {
			t.Fatalf("day %d recurrence: %v", day, err)
		}
	}
	s := journalOf(t, store)
	if api.writes != days*maxDailyAttempts || len(s.Pending) != 0 || len(s.Receipts) != 9*maxDailyAttempts {
		t.Fatalf("writes=%d pending=%d receipts=%d", api.writes, len(s.Pending), len(s.Receipts))
	}
}

func journalOf(t *testing.T, store *memoryJournal) journal {
	t.Helper()
	s, err := memorySession{store}.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// On 18 December 2026 flapping routes spent the day's 32 writes by 13:14 UTC,
// and every route that fired later waited for midnight (#7969).
func TestFlappingRoutesCannotSilenceARouteThatFiresLater(t *testing.T) {
	clock := time.Date(2026, 12, 18, 13, 0, 0, 0, time.UTC)
	store := &memoryJournal{}
	api := &fakeGitHub{}
	p := &publisher{api: api, store: store, now: func() time.Time { return clock }}
	busy := []string{"cnpg-backup", "cnpg-degraded", "crossplane-sync", "stranded-volume-attach"}
	flap := &flapper{fired: map[string]bool{}}
	deferred := false
	for range maxRouteAttempts + 1 {
		err := p.runAll(context.Background(), flap.next(clock, busy...))
		if err != nil && !errors.As(err, new(*retryError)) {
			t.Fatal(err)
		}
		deferred = deferred || err != nil
	}
	if !deferred || len(journalOf(t, store).Pending) == 0 {
		t.Fatal("the flapping routes never ran out of shared budget")
	}
	quiet := []string{}
	for _, name := range slices.Sorted(maps.Keys(routes)) {
		if !slices.Contains(busy, name) {
			quiet = append(quiet, name)
		}
	}
	for _, name := range quiet {
		before := len(api.issues)
		// The backlog of the flapping routes keeps the run visibly failing.
		if err := p.runAll(context.Background(), flap.next(clock, name)); !errors.As(err, new(*retryError)) {
			t.Fatalf("the backlog was not reported beside %s: %v", name, err)
		}
		if len(api.issues) != before+1 || !strings.Contains(api.issues[before].Body, routes[name]) {
			t.Fatalf("%s fired for the first time today and was not published", name)
		}
	}
	s := journalOf(t, store)
	if api.writes != s.AttemptCount || s.AttemptCount < ordinaryDailyAttempts || s.AttemptCount > maxDailyAttempts {
		t.Fatalf("want %d to %d counted daily writes, got writes=%d count=%d", ordinaryDailyAttempts, maxDailyAttempts, api.writes, s.AttemptCount)
	}
	for name, state := range s.Routes {
		if state.Attempts > maxRouteAttempts {
			t.Fatalf("%s exceeded its own share: %d", name, state.Attempts)
		}
	}
	// The next UTC day starts a new budget and drains the backlog in order.
	clock = time.Date(2026, 12, 19, 0, 1, 0, 0, time.UTC)
	want := map[string][]string{}
	for _, op := range s.Pending {
		want[op.Route] = append(want[op.Route], op.marker())
	}
	if err := p.runAll(context.Background(), nil); err != nil {
		t.Fatal("the backlog did not drain the next day", err)
	}
	if len(journalOf(t, store).Pending) != 0 {
		t.Fatal("deferred work was left behind")
	}
	for name, markers := range want {
		at := -1
		for _, marker := range markers {
			next := slices.IndexFunc(api.comments, func(c remoteComment) bool { return strings.Contains(c.Body, marker) })
			if next <= at {
				t.Fatalf("%s resumed out of order", name)
			}
			at = next
		}
	}
}

// An unconfirmed write used the route's held write: it is never handed back,
// and the writes held for the other routes stay held.
func TestAnUnconfirmedWriteUsesTheHeldWrite(t *testing.T) {
	s := &journal{Routes: map[string]routeState{"cnpg-backup": {Attempts: 1}}, AttemptCount: ordinaryDailyAttempts - maxRoutes + 1}
	repeat := operation{Route: "cnpg-backup", State: "firing"}
	first := operation{Route: "cnpg-degraded", State: "firing"}
	if budgetAllows(s, repeat) {
		t.Fatal("a repeat used a write held for another route")
	}
	if !budgetAllows(s, first) {
		t.Fatal("a route could not use its own held write")
	}
	s.AttemptCount--
	if !budgetAllows(s, repeat) {
		t.Fatal("a repeat could not use the shared budget")
	}
	// A journal written before routes were counted can already be full.
	s.AttemptCount = ordinaryDailyAttempts
	if budgetAllows(s, first) {
		t.Fatal("a held write exceeded the daily budget")
	}
}

func TestBlockedRouteDoesNotHoldBackAnotherRoute(t *testing.T) {
	unconfirmed := func(t *testing.T, p *publisher, api *fakeGitHub) {
		api.fail = errAmbiguous
		if err := p.run(context.Background(), ptr(eventAt("firing", 0))); !errors.Is(err, errAmbiguous) {
			t.Fatal(err)
		}
		api.fail = nil
	}
	for _, test := range []struct {
		name  string
		block func(*testing.T, *publisher, *fakeGitHub)
		check func(error) bool
	}{
		{name: "unconfirmed", block: unconfirmed, check: func(err error) bool { return errors.Is(err, errAmbiguous) }},
		{name: "deferred", block: func(t *testing.T, p *publisher, api *fakeGitHub) {
			api.fail = &retryError{after: fixtureTime.Add(2 * time.Hour)}
			if err := p.run(context.Background(), ptr(eventAt("firing", 0))); !errors.As(err, new(*retryError)) {
				t.Fatal(err)
			}
			api.fail = nil
		}, check: func(err error) bool { return errors.As(err, new(*retryError)) }},
		{name: "quarantined", block: func(t *testing.T, p *publisher, api *fakeGitHub) {
			unconfirmed(t, p, api)
			p.now = func() time.Time { return fixtureTime.Add(8 * 24 * time.Hour) }
		}, check: func(err error) bool { return errors.Is(err, errQuarantined) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			api := &fakeGitHub{}
			p := engine(t, t.TempDir(), api)
			test.block(t, p, api)
			other := observation{Route: "flux-reconciliation", State: "firing", ObservedAt: p.now().Add(-time.Minute)}
			if err := p.run(context.Background(), &other); !test.check(err) {
				t.Fatal("the blocked route's outcome was not reported", err)
			}
			if len(api.issues) != 1 || !strings.Contains(api.issues[0].Body, routes["flux-reconciliation"]) {
				t.Fatal("a blocked route held back another route")
			}
			s, err := readJournal(p.dir)
			if err != nil {
				t.Fatal(err)
			}
			if len(s.Pending) != 1 || s.Pending[0].Route != "cnpg-degraded" {
				t.Fatal("the blocked route lost its pending work")
			}
		})
	}
}

func TestFlappingRouteCannotSpendAnotherRoutesShare(t *testing.T) {
	api := &fakeGitHub{}
	p := engine(t, t.TempDir(), api)
	minute := 0
	flap := func() observation {
		state := "firing"
		if minute%2 == 1 {
			state = "healthy"
		}
		e := eventAt(state, minute)
		minute++
		return e
	}
	// Seven writes land and the eighth is kept for a condition.
	for range maxRouteAttempts - 1 {
		if err := p.run(context.Background(), ptr(flap())); err != nil {
			t.Fatal(err)
		}
	}
	// Its share is used: later transitions only update the waiting state.
	var held *heldError
	for range 4 * maxRoutePending {
		err := p.run(context.Background(), ptr(flap()))
		if err != nil && !errors.As(err, &held) {
			t.Fatal(err)
		}
	}
	if held == nil {
		t.Fatal("the used share was not reported")
	}
	other := eventAt("firing", minute)
	other.Route = "flux-reconciliation"
	err := p.runAll(context.Background(), []observation{flap(), other})
	if !errors.As(err, &held) || !slices.Equal(held.routes, []string{"cnpg-degraded"}) {
		t.Fatal("the waiting route was not named", err)
	}
	if api.writes != maxRouteAttempts+1 || !strings.Contains(api.issues[len(api.issues)-1].Body, routes["flux-reconciliation"]) {
		t.Fatalf("a flapping route held back a later firing route: writes=%d", api.writes)
	}
}

func TestRunNearItsDeadlineLeavesWorkForTheNextRun(t *testing.T) {
	api := &fakeGitHub{}
	p := engine(t, t.TempDir(), api)
	ctx, cancel := context.WithTimeout(context.Background(), operationReserve-time.Second)
	defer cancel()
	err := p.run(ctx, ptr(eventAt("firing", 0)))
	if !errors.As(err, new(*retryError)) || err.Error() != "alert publication deferred: publication time budget" ||
		errors.Is(err, errStore) || api.writes != 0 {
		t.Fatal("a run without time for a whole operation must report its deferral before any write", err)
	}
	s, err := readJournal(p.dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Pending) != 1 || s.Pending[0].Sent || s.Routes["cnpg-degraded"].State != "firing" {
		t.Fatal("the observation was not recorded, or its operation was started")
	}
	if err = p.run(context.Background(), nil); err != nil || api.writes != 1 {
		t.Fatal("the next run did not continue the left work", err)
	}
}

// slowSetup delays opening the journal, as a contended lock or slow storage
// read would.
type slowSetup struct {
	journalStore
	delay time.Duration
}

func (s slowSetup) Open(ctx context.Context) (journalSession, error) {
	time.Sleep(s.delay)
	return s.journalStore.Open(ctx)
}

type slowWriter struct {
	*fakeGitHub
	delay time.Duration
}

func (w slowWriter) write(ctx context.Context, op operation) error {
	time.Sleep(w.delay)
	return w.fakeGitHub.write(ctx, op)
}

// The reviewed timings, scaled down 20 times: 12 seconds of setup and a write
// that lands at 16 seconds, setup longer than the 15 seconds a shared budget
// would leave for starting a write, and a write that lands inside the reserve.
func TestLateWriteIsConfirmedInTheSameRun(t *testing.T) {
	const scale = 20
	for _, test := range []struct {
		name         string
		setup, write time.Duration
	}{
		{name: "slow setup", setup: 12 * time.Second / scale, write: 4 * time.Second / scale},
		{name: "setup past 15 seconds", setup: 16 * time.Second / scale, write: 4 * time.Second / scale},
		{name: "write lands inside the reserve", write: 20 * time.Second / scale},
	} {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeGitHub{}
			p := engine(t, t.TempDir(), fake)
			p.api = slowWriter{fakeGitHub: fake, delay: test.write}
			p.store = slowSetup{journalStore: localJournalStore{dir: p.dir}, delay: test.setup}
			p.setup, p.publish, p.reserve = setupTimeout/scale, publishTimeout/scale, operationReserve/scale
			if err := p.run(context.Background(), ptr(eventAt("firing", 0))); err != nil {
				t.Fatal("a landed write was left unconfirmed", err)
			}
			s, err := readJournal(p.dir)
			if err != nil {
				t.Fatal(err)
			}
			if fake.writes != 1 || len(s.Pending) != 0 || len(s.Receipts) != 1 {
				t.Fatalf("writes=%d pending=%d receipts=%d", fake.writes, len(s.Pending), len(s.Receipts))
			}
		})
	}
}

type failingFind struct {
	*fakeGitHub
	route string
	err   error
}

func (f failingFind) find(ctx context.Context, op operation) (receipt, error) {
	if op.Route == f.route {
		return receipt{}, f.err
	}
	return f.fakeGitHub.find(ctx, op)
}

func TestOneRoutesReadFailureDoesNotHoldBackAnother(t *testing.T) {
	for _, test := range []struct {
		name   string
		err    error
		global bool
	}{
		// What a 502 or a lost connection becomes for a read.
		{name: "server error", err: errors.New("alert GitHub read is unavailable")},
		{name: "rate limit", err: &retryError{after: fixtureTime.Add(2 * time.Hour)}, global: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeGitHub{}
			p := engine(t, t.TempDir(), fake)
			p.api = failingFind{fakeGitHub: fake, route: "cnpg-degraded", err: test.err}
			other := eventAt("firing", 1)
			other.Route = "flux-reconciliation"
			err := p.runAll(context.Background(), []observation{eventAt("firing", 0), other})
			if !errors.As(err, new(*retryError)) || errors.Is(err, errStore) {
				t.Fatal("the read failure was not a deferral", err)
			}
			s, err := readJournal(p.dir)
			if err != nil {
				t.Fatal(err)
			}
			if len(s.Pending) == 0 || s.Pending[0].Route != "cnpg-degraded" || !s.Pending[0].Sent || !s.Pending[0].RetryAt.After(p.now()) {
				t.Fatal("the failed read did not defer its own operation")
			}
			if test.global {
				if fake.writes != 1 || len(s.Pending) != 2 || s.Pending[1].Sent {
					t.Fatal("a failure that applies to every request did not stop the run")
				}
				return
			}
			if fake.writes != 2 || len(s.Pending) != 1 || len(s.Receipts) != 1 || !strings.Contains(fake.issues[1].Body, routes["flux-reconciliation"]) {
				t.Fatal("one route's read failure held back another route")
			}
		})
	}
}

// On 23 December 2026 one route used its eight writes by 05:29 UTC. Every later
// run failed until midnight, so the heartbeat reported the publisher down (#7969).
func TestUsedShareEndsOnAConditionAndPublishesOnlyTheNewestState(t *testing.T) {
	for _, test := range []struct {
		name string
		last string
	}{
		{name: "recovered", last: "healthy"},
		{name: "still firing", last: "firing"},
	} {
		t.Run(test.name, func(t *testing.T) {
			clock := time.Date(2026, 12, 23, 6, 0, 0, 0, time.UTC)
			store := &memoryJournal{}
			api := &fakeGitHub{}
			p := &publisher{api: api, store: store, now: func() time.Time { return clock }}
			observe := func(state string) error {
				clock = clock.Add(15 * time.Minute)
				return p.runAll(context.Background(), []observation{{Route: "cnpg-degraded", State: state, ObservedAt: clock, Complete: true}})
			}
			held := false
			for range maxRouteAttempts {
				for _, state := range []string{"firing", "healthy"} {
					err := observe(state)
					if err != nil && !errors.As(err, new(*heldError)) {
						t.Fatal("a used share failed the run", err)
					}
					held = held || err != nil
				}
			}
			if err := observe(test.last); !held || !errors.As(err, new(*heldError)) {
				t.Fatal("the waiting state was not reported", err)
			}
			if api.writes != maxRouteAttempts || !strings.Contains(api.comments[len(api.comments)-1].Body, "actionable condition") {
				t.Fatalf("the last write did not report a condition: writes=%d", api.writes)
			}
			if s := journalOf(t, store); len(s.Pending) != 1 || s.Pending[0].State != test.last {
				t.Fatalf("the newest state is not the only one waiting: %+v", s.Pending)
			}
			clock = time.Date(2026, 12, 24, 0, 1, 0, 0, time.UTC)
			if err := p.runAll(context.Background(), nil); err != nil {
				t.Fatal("the newest state was not published the next day", err)
			}
			if api.writes != maxRouteAttempts+1 || len(journalOf(t, store).Pending) != 0 {
				t.Fatalf("writes=%d", api.writes)
			}
		})
	}
}

// A write GitHub refused is not on the issue, so a used share still fails.
func TestARefusedLastWriteStillFailsTheRun(t *testing.T) {
	api := &fakeGitHub{}
	p := engine(t, t.TempDir(), api)
	for minute := range maxRouteAttempts - 2 {
		state := "firing"
		if minute%2 == 1 {
			state = "healthy"
		}
		if err := p.run(context.Background(), ptr(eventAt(state, minute))); err != nil {
			t.Fatal(err)
		}
	}
	api.fail = &retryError{after: p.now()}
	for range 2 {
		if err := p.run(context.Background(), ptr(eventAt("firing", maxRouteAttempts))); !errors.As(err, new(*retryError)) {
			t.Fatal(err)
		}
	}
	api.fail = nil
	if err := p.run(context.Background(), nil); !errors.As(err, new(*retryError)) {
		t.Fatal("an unpublished condition was reported as shown", err)
	}
}

// A recovery GitHub refuses must not take the last write when it is retried:
// the next condition would then wait a day behind an update that says recovered.
func TestARefusedRecoveryNeverTakesTheLastWrite(t *testing.T) {
	clock := fixtureTime
	store := &memoryJournal{}
	api := &fakeGitHub{}
	p := &publisher{api: api, store: store, now: func() time.Time { return clock }}
	observe := func(state string) error {
		clock = clock.Add(time.Minute)
		return p.runAll(context.Background(), []observation{{Route: "cnpg-degraded", State: state, ObservedAt: clock, Complete: true}})
	}
	// Five confirmed updates end on a condition. The recovery is refused twice,
	// which leaves one write.
	for i := range maxRouteAttempts - 3 {
		if err := observe([]string{"firing", "healthy"}[i%2]); err != nil {
			t.Fatal(err)
		}
	}
	api.fail = &retryError{after: clock}
	if err := observe("healthy"); !errors.As(err, new(*retryError)) {
		t.Fatal("a refused write was not reported", err)
	}
	if err := p.runAll(context.Background(), nil); !errors.As(err, new(*retryError)) {
		t.Fatal("a refused write was not reported", err)
	}
	api.fail = nil
	before := len(api.comments)
	if err := p.runAll(context.Background(), nil); !errors.As(err, new(*heldError)) || len(api.comments) != before {
		t.Fatal("a retried recovery took the last write", err)
	}
	// The condition returns and replaces the waiting recovery.
	if err := observe("firing"); err != nil {
		t.Fatal("the last write did not report the condition", err)
	}
	s := journalOf(t, store)
	if len(api.comments) != before+1 || !strings.Contains(api.comments[before].Body, "actionable condition") || len(s.Pending) != 0 || s.Routes["cnpg-degraded"].Shown != "firing" {
		t.Fatalf("the issue does not end on the condition: %+v", s)
	}
	if err := observe("healthy"); !errors.As(err, new(*heldError)) {
		t.Fatal("a held recovery failed the run", err)
	}
}

// Success needs proof that the issue shows a condition. A journal whose last
// confirmed update says recovered, or that recorded none, still fails the run.
func TestAUsedShareWithoutAShownConditionFailsTheRun(t *testing.T) {
	for _, shown := range []string{"healthy", ""} {
		t.Run("shown "+shown, func(t *testing.T) {
			id := strings.Repeat("a", 32)
			s := journal{Version: 1, AttemptDay: fixtureTime.Format("2006-01-02"), AttemptCount: maxRouteAttempts, Routes: map[string]routeState{
				"cnpg-degraded": {ObservedAt: fixtureTime.Add(-time.Minute), State: "healthy", Episode: id, Issue: 1, Attempts: maxRouteAttempts, Shown: shown},
			}}
			store := &memoryJournal{}
			if err := (memorySession{store}).Save(context.Background(), s); err != nil {
				t.Fatal(err)
			}
			api := &fakeGitHub{}
			p := &publisher{api: api, store: store, now: func() time.Time { return fixtureTime }}
			err := p.runAll(context.Background(), []observation{{Route: "cnpg-degraded", State: "firing", ObservedAt: fixtureTime, Complete: true}})
			if errors.As(err, new(*heldError)) || !errors.As(err, new(*retryError)) ||
				err.Error() != "alert publication deferred: local publication quota: cnpg-degraded" || api.writes != 0 {
				t.Fatal("an unseen condition must wait and report the local quota", err)
			}
		})
	}
}
