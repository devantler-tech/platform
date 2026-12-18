package main

import (
	"context"
	"encoding/json"
	"errors"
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

// Writes at the same time each UTC day put nine days of the write budget
// inside one rolling eight-day receipt window.
func TestNineUTCDaysOfWritesNeverOverflowReceipts(t *testing.T) {
	start := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	clock := start
	store := &memoryJournal{}
	api := &fakeGitHub{}
	p := &publisher{api: api, store: store, now: func() time.Time { return clock }}
	flapping := []string{"cnpg-backup", "cnpg-degraded", "crossplane-sync", "flux-reconciliation"}
	if len(flapping)*maxRouteAttempts != maxDailyAttempts {
		t.Fatal("the schedule must spend the whole daily budget")
	}
	const days = 10
	for day := range days {
		clock = start.AddDate(0, 0, day)
		for run := range maxRouteAttempts {
			state := "firing"
			if run%2 == 1 {
				state = "healthy"
			}
			var events []observation
			for _, route := range flapping {
				events = append(events, observation{Route: route, State: state, ObservedAt: clock.Add(-time.Hour + time.Duration(run)*time.Second), Complete: true})
			}
			if err := p.runAll(context.Background(), events); err != nil {
				t.Fatalf("day %d run %d: %v", day, run, err)
			}
		}
	}
	s, err := memorySession{store}.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if api.writes != days*maxDailyAttempts || len(s.Pending) != 0 || len(s.Receipts) != 9*maxDailyAttempts {
		t.Fatalf("writes=%d pending=%d receipts=%d", api.writes, len(s.Pending), len(s.Receipts))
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
	for range maxRouteAttempts {
		if err := p.run(context.Background(), ptr(flap())); err != nil {
			t.Fatal(err)
		}
	}
	// Its share is spent: later transitions wait in its own outbox share.
	for range maxRoutePending {
		if err := p.run(context.Background(), ptr(flap())); !errors.As(err, new(*retryError)) {
			t.Fatal(err)
		}
	}
	other := eventAt("firing", minute)
	other.Route = "flux-reconciliation"
	err := p.runAll(context.Background(), []observation{flap(), other})
	if !errors.Is(err, errFull) {
		t.Fatal("the flapping route's full share was not reported", err)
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
	if !errors.As(err, new(*retryError)) || errors.Is(err, errStore) || api.writes != 0 {
		t.Fatal("a run without time for a whole operation started one", err)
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
