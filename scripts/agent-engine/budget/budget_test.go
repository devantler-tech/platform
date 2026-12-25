package budget

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func open(t *testing.T, dir string, limits Limits, c *clock) *Ledger {
	t.Helper()
	l, err := Open(filepath.Join(dir, "ledger.jsonl"), filepath.Join(dir, "stop"), limits, c.now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func newClock() *clock { return &clock{time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)} }

func TestEachLimitStopsTheCallThatWouldCrossIt(t *testing.T) {
	for name, limits := range map[string]Limits{
		"run":   {Month: 100, Day: 100, Run: 10},
		"day":   {Month: 100, Day: 10, Run: 100},
		"month": {Month: 10, Day: 100, Run: 100},
		"zero":  {},
	} {
		t.Run(name, func(t *testing.T) {
			l := open(t, t.TempDir(), limits, newClock())
			if name != "zero" {
				if _, err := l.Reserve("r", "lane", 10); err != nil {
					t.Fatalf("exactly the limit must be allowed: %v", err)
				}
			}
			if _, err := l.Reserve("r", "lane", 1); !errors.Is(err, ErrDenied) {
				t.Fatalf("want denial, got %v", err)
			}
		})
	}
}

func TestSettlingReturnsWhatWasNotSpentAndSurvivesRestart(t *testing.T) {
	dir, c := t.TempDir(), newClock()
	l := open(t, dir, Limits{100, 100, 100}, c)
	a, _ := l.Reserve("r", "lane", 60)
	if err := l.Settle(a, 5); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Reserve("r", "lane", 30); err != nil { // never settled: a crash
		t.Fatal(err)
	}
	_ = l.Close()
	if got := open(t, dir, Limits{100, 100, 100}, c).Totals("r"); got != (Totals{35, 35, 35}) {
		t.Fatalf("got %+v", got)
	}
}

func TestDayAndMonthRollOver(t *testing.T) {
	c := newClock()
	l := open(t, t.TempDir(), Limits{Month: 15, Day: 10, Run: 100}, c)
	if _, err := l.Reserve("a", "lane", 10); err != nil {
		t.Fatal(err)
	}
	c.t = c.t.AddDate(0, 0, 1)
	if _, err := l.Reserve("b", "lane", 6); !errors.Is(err, ErrDenied) {
		t.Fatal("the month still counts yesterday")
	}
	if _, err := l.Reserve("b", "lane", 5); err != nil {
		t.Fatal(err)
	}
	c.t = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := l.Reserve("c", "lane", 10); err != nil {
		t.Fatal(err)
	}
}

func TestStopSwitchAndDoubtDeny(t *testing.T) {
	dir := t.TempDir()
	l := open(t, dir, Limits{100, 100, 100}, newClock())
	stop := filepath.Join(dir, "stop")
	if err := os.WriteFile(stop, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Reserve("r", "lane", 1); !errors.Is(err, ErrDenied) {
		t.Fatal("the stop switch must deny")
	}
	_ = os.Remove(stop)
	l.stopFile = filepath.Join(dir, "ledger.jsonl", "unreadable")
	if _, err := l.Reserve("r", "lane", 1); !errors.Is(err, ErrDenied) {
		t.Fatal("a switch that cannot be read must deny")
	}
	l.stopFile = stop
	_ = l.file.Close()
	if _, err := l.Reserve("r", "lane", 1); !errors.Is(err, ErrDenied) {
		t.Fatal("a ledger that cannot be written must deny")
	}
	if err := l.Check(); !errors.Is(err, ErrDenied) {
		t.Fatal("a broken ledger must stay closed")
	}
}

func TestADamagedLedgerDoesNotOpen(t *testing.T) {
	good := `{"time":"2026-12-25T12:00:00Z","kind":"reserve","id":0,"run":"r","amount":5}` + "\n"
	for name, body := range map[string]string{
		"cut off":           good + `{"time":"2026`,
		"not json":          "x\n",
		"repeated":          good + good,
		"settles nothing":   strings.Replace(good, "reserve", "settle", 1),
		"negative":          strings.Replace(good, `"amount":5`, `"amount":-5`, 1),
		"unknown operation": strings.Replace(good, "reserve", "refund", 1),
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "l")
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Open(path, path+".stop", Limits{100, 100, 100}, time.Now); err == nil {
				t.Fatal("want an error")
			}
		})
	}
}

func TestParallelCallsCannotOvershoot(t *testing.T) {
	l := open(t, t.TempDir(), Limits{Month: 50, Day: 50, Run: 50}, newClock())
	var wg sync.WaitGroup
	for range 40 {
		wg.Go(func() { _, _ = l.Reserve("r", "lane", 7) })
	}
	wg.Wait()
	if got := l.Totals("r").Run; got != 49 {
		t.Fatalf("got %d, want 49", got)
	}
}
