// Package budget keeps the agent engine's spend below limits an agent cannot
// change. Money is reserved before a model call and settled after it, so the
// call that would cross a limit never starts. Every doubt counts as spent.
package budget

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

// Micro is a millionth of a US dollar.
type Micro int64

// USD converts dollars to Micro.
func USD(dollars float64) Micro { return Micro(dollars * 1e6) }

func (m Micro) String() string { return fmt.Sprintf("$%.4f", float64(m)/1e6) }

// Limits are the most the engine may spend. A limit of zero allows nothing.
type Limits struct {
	Month Micro `json:"month"`
	Day   Micro `json:"day"`
	Run   Micro `json:"run"`
}

// ErrDenied is returned when a call may not start.
var ErrDenied = errors.New("budget denied")

type entry struct {
	Time   time.Time `json:"time"`
	Kind   string    `json:"kind"` // reserve or settle
	ID     int64     `json:"id"`
	Run    string    `json:"run,omitempty"`
	Lane   string    `json:"lane,omitempty"`
	Amount Micro     `json:"amount"`
}

type charge struct {
	at     time.Time
	run    string
	amount Micro
}

// Ledger is an append-only file of reservations and settlements. One process
// owns it. A reservation that was never settled stays charged in full.
type Ledger struct {
	mu       sync.Mutex
	file     *os.File
	limits   Limits
	stopFile string
	now      func() time.Time
	charges  map[int64]charge
	settled  map[int64]bool
	next     int64
	broken   error
}

// Open reads the ledger. A ledger that cannot be read completely is an error:
// the engine must not guess what it has spent.
func Open(path, stopFile string, limits Limits, now func() time.Time) (*Ledger, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open ledger: %w", err)
	}
	ledger := &Ledger{
		file: file, limits: limits, stopFile: stopFile, now: now,
		charges: map[int64]charge{}, settled: map[int64]bool{},
	}
	if err := ledger.load(); err != nil {
		_ = file.Close()
		return nil, err
	}
	return ledger, nil
}

func (l *Ledger) load() error {
	reader := bufio.NewReader(l.file)
	for line := 1; ; line++ {
		raw, err := reader.ReadBytes('\n')
		if errors.Is(err, io.EOF) && len(raw) == 0 {
			return nil
		}
		if err != nil {
			return fmt.Errorf("ledger line %d is incomplete: %w", line, err)
		}
		var e entry
		if err := json.Unmarshal(raw, &e); err != nil {
			return fmt.Errorf("ledger line %d: %w", line, err)
		}
		if err := l.apply(e); err != nil {
			return fmt.Errorf("ledger line %d: %w", line, err)
		}
	}
}

func (l *Ledger) apply(e entry) error {
	if e.Amount < 0 {
		return errors.New("negative amount")
	}
	switch e.Kind {
	case "reserve":
		if _, exists := l.charges[e.ID]; exists {
			return fmt.Errorf("reservation %d repeated", e.ID)
		}
		l.charges[e.ID] = charge{at: e.Time, run: e.Run, amount: e.Amount}
		l.next = max(l.next, e.ID+1)
	case "settle":
		c, exists := l.charges[e.ID]
		if !exists || l.settled[e.ID] {
			return fmt.Errorf("settlement %d has no open reservation", e.ID)
		}
		c.amount = e.Amount
		l.charges[e.ID] = c
		l.settled[e.ID] = true
	default:
		return fmt.Errorf("unknown kind %q", e.Kind)
	}
	return nil
}

func (l *Ledger) append(e entry) error {
	raw, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if _, err := l.file.Write(append(raw, '\n')); err != nil {
		return err
	}
	return l.file.Sync()
}

// Totals is what counts against each limit right now.
type Totals struct {
	Month, Day, Run Micro
}

func (l *Ledger) totals(run string) Totals {
	now := l.now().UTC()
	var t Totals
	for _, c := range l.charges {
		at := c.at.UTC()
		if at.Year() == now.Year() && at.Month() == now.Month() {
			t.Month += c.amount
			if at.Day() == now.Day() {
				t.Day += c.amount
			}
		}
		if c.run == run {
			t.Run += c.amount
		}
	}
	return t
}

// Totals reports the spend that counts against the limits.
func (l *Ledger) Totals(run string) Totals {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.totals(run)
}

// stopped reports whether the stop switch is on. Only a clear "it is not
// there" counts as off.
func (l *Ledger) stopped() error {
	_, err := os.Stat(l.stopFile)
	switch {
	case err == nil:
		return fmt.Errorf("%w: the stop switch is on", ErrDenied)
	case errors.Is(err, os.ErrNotExist):
		return nil
	default:
		return fmt.Errorf("%w: the stop switch cannot be read: %w", ErrDenied, err)
	}
}

// Check reports whether the engine may start work at all.
func (l *Ledger) Check() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.check()
}

func (l *Ledger) check() error {
	if l.broken != nil {
		return fmt.Errorf("%w: the ledger failed earlier: %w", ErrDenied, l.broken)
	}
	return l.stopped()
}

// Reserve charges the most a call can cost before it starts.
func (l *Ledger) Reserve(run, lane string, amount Micro) (int64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.check(); err != nil {
		return 0, err
	}
	if run == "" || amount <= 0 {
		return 0, fmt.Errorf("%w: a reservation needs a run and an amount", ErrDenied)
	}
	t := l.totals(run)
	for _, limit := range []struct {
		name      string
		used, max Micro
	}{{"run", t.Run, l.limits.Run}, {"day", t.Day, l.limits.Day}, {"month", t.Month, l.limits.Month}} {
		// Compared by subtraction, so a huge amount cannot overflow.
		if amount > limit.max-limit.used {
			return 0, fmt.Errorf("%w: %s limit %s, used %s, this call could cost %s",
				ErrDenied, limit.name, limit.max, limit.used, amount)
		}
	}
	e := entry{Time: l.now().UTC(), Kind: "reserve", ID: l.next, Run: run, Lane: lane, Amount: amount}
	if err := l.append(e); err != nil {
		l.broken = err
		return 0, fmt.Errorf("%w: ledger write: %w", ErrDenied, err)
	}
	return e.ID, l.apply(e)
}

// Settle replaces a reservation with the real cost. When that cannot be
// recorded, the reservation stands and no further call is allowed.
func (l *Ledger) Settle(id int64, amount Micro) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.broken != nil {
		return l.broken
	}
	c, exists := l.charges[id]
	if !exists || l.settled[id] || amount < 0 {
		return fmt.Errorf("settlement %d is not valid", id)
	}
	e := entry{Time: l.now().UTC(), Kind: "settle", ID: id, Run: c.run, Amount: amount}
	if err := l.append(e); err != nil {
		l.broken = err
		return fmt.Errorf("ledger write: %w", err)
	}
	return l.apply(e)
}

// Close closes the ledger file.
func (l *Ledger) Close() error { return l.file.Close() }
