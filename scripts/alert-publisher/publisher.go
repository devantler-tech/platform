package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// Only fixed, reviewed public vocabulary crosses the publisher boundary.
// Source labels, resource identities, diagnostics and URLs are never inputs.
// Every route is owned by the public Platform repository. The deployment maps
// a signal it cannot attribute to platform-alert; it never drops the signal and
// never derives a route from the signal's own text.
var routes = map[string]string{
	"cnpg-degraded":                 "Database health requires investigation",
	"mail-drift-check":              "Company mail configuration check requires attention",
	"cnpg-backup":                   "Database base backup requires investigation",
	"coroot-incident":               "Application service level requires investigation",
	"cronjob-failure":               "Scheduled platform job requires attention",
	"crossplane-provider-unhealthy": "Crossplane provider health requires investigation",
	"crossplane-sync":               "Crossplane resource sync requires investigation",
	"flux-ascoachingogvaner":        "AS Coaching og Vaner reconciliation requires investigation",
	"flux-business-site":            "Devantler Tech website reconciliation requires investigation",
	"flux-eksempelby-cykler":        "Eksempelby Cykler reconciliation requires investigation",
	"flux-khoist-documentation":     "KHoist documentation reconciliation requires investigation",
	"flux-reconciliation":           "Flux reconciliation requires investigation",
	"flux-wedding-app":              "Wedding App reconciliation requires investigation",
	"flux-world-at-ruin":            "World at Ruin reconciliation requires investigation",
	"kubescape-runtime":             "Runtime threat detection requires investigation",
	"longhorn-disk-space":           "Storage disk space requires attention",
	"longhorn-disk-space-critical":  "Storage disk space is critically low",
	"platform-alert":                "Platform alert requires investigation",
	"posture-staleness":             "Security posture scan freshness requires attention",
	"prune-protected-orphan":        "Prune-protected resource cleanup requires attention",
	"stranded-autoscaler-node":      "Autoscaler node registration requires investigation",
	"stranded-volume-attach":        "Volume attachment requires investigation",
	"velero-backup-result":          "Nightly backup result requires investigation",
	"velero-maintenance-oom":        "Backup repository maintenance requires investigation",
}

// Bounds of the journal. Each route also has its own share of the outbox and
// of the daily write budget, so one blocked or flapping route cannot use up
// what the other routes need. One write a day is also held for every route
// that has not attempted one yet, so several flapping routes together cannot
// silence a route that fires for the first time that day. One extra write
// lets a route fire again after its recovery was confirmed.
const (
	maxRoutes             = 24
	ordinaryDailyAttempts = 32
	maxDailyAttempts      = ordinaryDailyAttempts + 1
	maxRouteAttempts      = ordinaryDailyAttempts / 4
	maxRoutePending       = 3
	maxPending            = maxRoutes * maxRoutePending
	// Receipts are kept for a rolling eight days, which touch nine UTC days of
	// the write budget. Each route can also confirm one write it sent before
	// that window began.
	maxReceipts     = 9*maxDailyAttempts + maxRoutes
	maxObservations = 32
	// A run bounds its setup (opening storage, reading the journal and
	// recording observations) and its publication separately, so slow setup
	// never takes time from publication.
	setupTimeout   = 45 * time.Second
	publishTimeout = 45 * time.Second
	// A new write starts only while this much of publication remains: enough
	// to save its intent and finish the write before the deadline.
	operationReserve = 30 * time.Second
)

var (
	errInput       = errors.New("invalid alert observation")
	errStore       = errors.New("alert state is unavailable or invalid")
	errFull        = errors.New("alert outbox capacity requires attention")
	errAmbiguous   = errors.New("alert write is unconfirmed; reconcile before retrying")
	errQuarantined = errors.New("alert publication requires operator reconciliation")
)

// Retry reasons are fixed diagnostic labels. Requests and journal values do not
// supply their text.
type retryReason string

const (
	retryAuthentication retryReason = "GitHub authentication was refused"
	retryRefused        retryReason = "GitHub refused publication"
	retryRateLimit      retryReason = "GitHub rate limit"
	retryAllowance      retryReason = "local publication quota"
	retryTimeBudget     retryReason = "publication time budget"
	retryScheduled      retryReason = "retry scheduled"
	retryRead           retryReason = "publication read could not be confirmed"
)

type retryError struct {
	after  time.Time
	reason retryReason
	route  string
}

func (e *retryError) Error() string {
	if e.reason == "" {
		return "alert publication deferred"
	}
	message := "alert publication deferred: " + string(e.reason)
	if _, known := routes[e.route]; e.reason == retryAllowance && known {
		message += ": " + e.route
	}
	return message
}

// refusal names the routes whose observations an invocation did not record.
// The names come from the fixed vocabulary, never from input text.
type refusal struct {
	cause  error
	routes []string
}

func (e *refusal) Error() string {
	return e.cause.Error() + "; not recorded: " + strings.Join(e.routes, ", ")
}
func (e *refusal) Unwrap() error { return e.cause }

type observation struct {
	Route      string    `json:"route"`
	State      string    `json:"state"`
	ObservedAt time.Time `json:"observedAt"`
	Complete   bool      `json:"complete"`
}

func decodeObservation(r io.Reader) (observation, error) {
	var v observation
	b, err := io.ReadAll(io.LimitReader(r, 4097))
	if err != nil || len(b) > 4096 {
		return v, errInput
	}
	d := json.NewDecoder(strings.NewReader(string(b)))
	start, err := d.Token()
	if err != nil || start != json.Delim('{') {
		return observation{}, errInput
	}
	seen := map[string]bool{}
	for d.More() {
		key, keyErr := d.Token()
		name, ok := key.(string)
		if keyErr != nil || !ok || seen[name] {
			return observation{}, errInput
		}
		seen[name] = true
		var target any
		switch name {
		case "route":
			target = &v.Route
		case "state":
			target = &v.State
		case "observedAt":
			target = &v.ObservedAt
		case "complete":
			target = &v.Complete
		default:
			return observation{}, errInput
		}
		var value json.RawMessage
		if d.Decode(&value) != nil || string(value) == "null" || json.Unmarshal(value, target) != nil {
			return observation{}, errInput
		}
	}
	end, err := d.Token()
	if err != nil || end != json.Delim('}') || !errors.Is(d.Decode(new(any)), io.EOF) {
		return observation{}, errInput
	}
	if _, ok := routes[v.Route]; !ok {
		return observation{}, errInput
	}
	if v.State != "firing" && v.State != "healthy" && v.State != "unknown" {
		return observation{}, errInput
	}
	if v.ObservedAt.IsZero() || v.State == "healthy" && !v.Complete {
		return observation{}, errInput
	}
	return v, nil
}

// heldError reports routes that used their own share of the day's writes. Their
// issue is confirmed to show a condition (see routeState.Shown) and their newest
// state follows the next UTC day, so nothing an operator must act on is missing.
type heldError struct{ routes []string }

func (e *heldError) Error() string {
	return "daily write share used; the newest state waits for the next UTC day: " + strings.Join(e.routes, ", ")
}

type routeState struct {
	ObservedAt time.Time `json:"observedAt"`
	State      string    `json:"state"`
	Episode    string    `json:"episode"`
	Issue      int       `json:"issue"`
	// Attempts counts this route's writes on the journal's AttemptDay.
	Attempts int `json:"attempts"`
	// Shown is the state of the last confirmed update, which is what an
	// operator reads on the issue. It is empty until one is confirmed.
	Shown string `json:"shown,omitempty"`
}

// showsCondition reports whether the last confirmed update tells an operator
// that the route still needs attention. No evidence means no.
func (r routeState) showsCondition() bool { return r.Shown != "" && r.Shown != "healthy" }

type operation struct {
	ID        string    `json:"id"`
	Episode   string    `json:"episode"`
	Route     string    `json:"route"`
	State     string    `json:"state"`
	CreatedAt time.Time `json:"createdAt"`
	Issue     int       `json:"issue"`
	Sent      bool      `json:"sent"`
	Attempts  int       `json:"attempts"`
	RetryAt   time.Time `json:"retryAt"`
}
type receipt struct {
	Issue   int
	Comment int
}
type deliveryReceipt struct {
	Operation  string    `json:"operation"`
	Issue      int       `json:"issue"`
	Comment    int       `json:"comment"`
	VerifiedAt time.Time `json:"verifiedAt"`
}
type remoteIssue struct {
	Number int
	Body   string
}
type remoteComment struct {
	Issue int
	ID    int
	Body  string
}
type journal struct {
	Version      int                   `json:"version"`
	Routes       map[string]routeState `json:"routes"`
	Pending      []operation           `json:"pending"`
	Receipts     []deliveryReceipt     `json:"receipts"`
	AttemptDay   string                `json:"attemptDay"`
	AttemptCount int                   `json:"attemptCount"`
}
type githubAPI interface {
	verify(context.Context) error
	find(context.Context, operation) (receipt, error)
	isOpen(context.Context, int) (bool, error)
	write(context.Context, operation) error
}
type publisher struct {
	dir   string
	api   githubAPI
	now   func() time.Time
	store journalStore
	// Zero values use setupTimeout, publishTimeout and operationReserve.
	setup, publish, reserve time.Duration
}

func orDefault(value, fallback time.Duration) time.Duration {
	if value > 0 {
		return value
	}
	return fallback
}

func opaqueID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", errStore
	}
	return hex.EncodeToString(b), nil
}
func (o operation) marker() string { return "<!-- alert-publisher:v1 operation=" + o.ID + " -->" }
func (o operation) body() string {
	message := "The detector reports an actionable condition. Investigate and track remediation in this issue."
	if o.State == "healthy" {
		message = "A complete detector observation reports recovery. This observation does not close outstanding remediation."
	}
	if o.State == "unknown" {
		message = "The signal is unconfirmed. Investigate the detector and retain any outstanding remediation."
	}
	mention := ""
	if o.Issue == 0 {
		mention = "\n\n@devantler"
	}
	return "> 🤖 Generated by the Agentic Engineer\n\n" + routes[o.Route] + ".\n\n" + message + mention + "\n\n" + o.marker()
}

func (p *publisher) run(ctx context.Context, e *observation) error {
	if e == nil {
		return p.runAll(ctx, nil)
	}
	return p.runAll(ctx, []observation{*e})
}

// admit checks one observation as strictly as JSON input, and against the clock.
func admit(e observation, now time.Time) error {
	b, err := json.Marshal(e)
	if err != nil {
		return errInput
	}
	if _, err = decodeObservation(strings.NewReader(string(b))); err != nil {
		return err
	}
	if e.ObservedAt.After(now.Add(5*time.Minute)) || e.ObservedAt.Before(now.Add(-7*24*time.Hour)) {
		return errInput
	}
	return nil
}

// runAll records the observations of one invocation in a single journal
// commit, then publishes pending work. An invalid, duplicated, conflicting or
// over-capacity observation refuses only its own route: the other routes are
// still recorded and pending work still drains. The result then names every
// refused route, so the invocation still fails visibly.
func (p *publisher) runAll(ctx context.Context, events []observation) error {
	now := p.now().UTC()
	if len(events) > maxObservations {
		return errInput
	}
	refused := map[error]map[string]bool{errInput: {}, errFull: {}}
	refuse := func(cause error, route string) {
		if _, ok := routes[route]; !ok {
			route = "an unrecognized route"
		}
		refused[cause][route] = true
	}
	count := map[string]int{}
	for _, e := range events {
		count[e.Route]++
	}
	admitted := make([]observation, 0, len(events))
	for _, e := range events {
		// One observation per route and invocation: two could disagree.
		if admit(e, now) != nil || count[e.Route] > 1 {
			refuse(errInput, e.Route)
			continue
		}
		admitted = append(admitted, e)
	}
	store := p.store
	if store == nil {
		store = localJournalStore{dir: p.dir}
	}
	setup, cancelSetup := context.WithTimeout(ctx, orDefault(p.setup, setupTimeout))
	defer cancelSetup()
	session, err := store.Open(setup)
	if err != nil {
		return err
	}
	defer session.Close()
	s, err := session.Read(setup)
	if err != nil {
		return err
	}
	recorded := false
	for _, e := range admitted {
		old := s.Routes[e.Route]
		if e.ObservedAt.Equal(old.ObservedAt) && e.State != old.State {
			refuse(errInput, e.Route)
			continue
		}
		if !e.ObservedAt.After(old.ObservedAt) {
			continue
		}
		changed := old.State != e.State
		old.State = e.State
		old.ObservedAt = e.ObservedAt
		if changed && (e.State == "firing" || old.Episode != "") {
			if i := heldOperation(&s, e.Route, now); i >= 0 {
				// Only the newest waiting state is worth a write tomorrow.
				s.Pending[i].State = e.State
				s.Pending[i].CreatedAt = now
				s.Routes[e.Route] = old
				recorded = true
				continue
			}
			if len(s.Pending) >= maxPending || pendingFor(s.Pending, e.Route) >= maxRoutePending {
				refuse(errFull, e.Route)
				continue
			}
			if old.Episode == "" {
				old.Episode, err = opaqueID()
				if err != nil {
					return err
				}
			}
			id, idErr := opaqueID()
			if idErr != nil {
				return idErr
			}
			s.Pending = append(s.Pending, operation{ID: id, Episode: old.Episode, Route: e.Route, State: e.State, CreatedAt: now})
		}
		s.Routes[e.Route] = old
		recorded = true
	}
	if recorded {
		if err = session.Save(setup, s); err != nil {
			return err
		}
	}
	// Publication's budget starts only now, after setup.
	publish, cancelPublish := context.WithTimeout(ctx, orDefault(p.publish, publishTimeout))
	defer cancelPublish()
	err = p.drain(publish, session, &s)
	var all []error
	for _, cause := range []error{errInput, errFull} {
		if len(refused[cause]) > 0 {
			all = append(all, &refusal{cause: cause, routes: slices.Sorted(maps.Keys(refused[cause]))})
		}
	}
	if len(all) == 0 {
		return err
	}
	return errors.Join(append(all, err)...)
}

// budgetAllows preserves one write for every untouched route. When those
// reservations fill the ordinary budget, only firing after a confirmed
// recovery can use the extra write. Counts already reflect the current day.
func budgetAllows(s *journal, op operation) bool {
	route := s.Routes[op.Route]
	if s.AttemptCount >= maxDailyAttempts || route.Attempts >= maxRouteAttempts {
		return false
	}
	held := 0
	for route := range routes {
		if s.Routes[route].Attempts == 0 {
			held++
		}
	}
	if route.Attempts == 0 {
		// At the ordinary cap, a first write can use its reservation only
		// when the extra attempt was already spent and this is the last one held.
		return s.AttemptCount < ordinaryDailyAttempts || s.AttemptCount+held == maxDailyAttempts
	}
	limit := ordinaryDailyAttempts
	if op.State == "firing" && route.Shown == "healthy" {
		limit = maxDailyAttempts
	}
	return s.AttemptCount+held < limit
}

// shareUsed reports whether a route's own share leaves no write for a state
// today. A recovery never takes the last one, so the last write of a used share
// always reports a condition that still needs attention.
func shareUsed(attempts int, state string) bool {
	return attempts >= maxRouteAttempts || state == "healthy" && attempts == maxRouteAttempts-1
}

// heldOperation returns the index of the route's operation that waits only for
// its share of the next UTC day, or -1. It was never sent, or GitHub refused it,
// so nobody has seen the state it carries.
func heldOperation(s *journal, route string, now time.Time) int {
	if s.AttemptDay != now.Format("2006-01-02") {
		return -1
	}
	for i, op := range slices.Backward(s.Pending) {
		if op.Route != route {
			continue
		}
		if !op.Sent && shareUsed(s.Routes[route].Attempts, op.State) {
			return i
		}
		break
	}
	return -1
}

func pendingFor(pending []operation, route string) int {
	n := 0
	for _, op := range pending {
		if op.Route == route {
			n++
		}
	}
	return n
}

// nextOperation returns the index of the first operation that heads its route
// and whose route is not blocked in this run, or -1. Each route keeps its order.
func nextOperation(pending []operation, blocked map[string]bool) int {
	seen := map[string]bool{}
	for i, op := range pending {
		if seen[op.Route] {
			continue
		}
		seen[op.Route] = true
		if !blocked[op.Route] {
			return i
		}
	}
	return -1
}

// canStartWrite reports whether enough of publication remains to save a new
// write's intent and finish the write. Confirming a sent write needs no reserve.
func (p *publisher) canStartWrite(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	deadline, ok := ctx.Deadline()
	return !ok || time.Until(deadline) >= orDefault(p.reserve, operationReserve)
}

// deferOperation defers the operation at i after a read failed. It reports
// whether the failure applies to every request (authentication, a rate limit,
// or the journal itself), which stops the run. Any other read failure is the
// operation's own and defers only its route.
func (p *publisher) deferOperation(ctx context.Context, session journalSession, err error, s *journal, i int) (bool, error) {
	deferred := p.deferRead(ctx, session, err, s, i)
	return errors.As(err, new(*retryError)) || !errors.As(deferred, new(*retryError)), deferred
}

// worse keeps the outcome an operator most needs to see.
func worse(current, next error) error {
	rank := func(err error) int {
		switch {
		case err == nil:
			return 0
		case errors.As(err, new(*heldError)):
			return 1
		case errors.Is(err, errStore) || errors.Is(err, errFull):
			return 5
		case errors.Is(err, errQuarantined):
			return 4
		case errors.Is(err, errAmbiguous):
			return 3
		default:
			return 2
		}
	}
	if rank(next) > rank(current) {
		return next
	}
	return current
}

// drain publishes pending work route by route. A route whose next operation
// cannot proceed now (deferred, unconfirmed, quarantined or out of its daily
// share, or failed a read of its own) is skipped for the rest of the run, so it
// never holds back another route. A failure that applies to every request stops
// the run. A new write starts only within the reserve; confirming a sent write
// always proceeds. The next run continues whatever this one leaves.
func (p *publisher) drain(ctx context.Context, session journalSession, s *journal) error {
	var outcome error
	var held heldError
	blocked := map[string]bool{}
	for {
		i := nextOperation(s.Pending, blocked)
		if i < 0 {
			return outcome
		}
		now := p.now().UTC()
		if ctx.Err() != nil {
			return worse(outcome, &retryError{after: now, reason: retryTimeBudget})
		}
		op := s.Pending[i]
		skip := func(err error) {
			blocked[op.Route] = true
			outcome = worse(outcome, err)
		}
		if now.Sub(op.CreatedAt) > 7*24*time.Hour {
			skip(errQuarantined)
			continue
		}
		if now.Before(op.RetryAt) {
			skip(&retryError{after: op.RetryAt, reason: retryScheduled})
			continue
		}
		if op.Sent {
			if err := p.api.verify(ctx); err != nil {
				return worse(outcome, p.deferRead(ctx, session, err, s, i))
			}
			r, err := p.api.find(ctx, op)
			if errors.Is(err, errQuarantined) {
				skip(errQuarantined)
				continue
			}
			if err != nil {
				global, deferred := p.deferOperation(ctx, session, err, s, i)
				if global {
					return worse(outcome, deferred)
				}
				skip(deferred)
				continue
			}
			if r.Issue == 0 {
				skip(errAmbiguous)
				continue
			}
			now = p.now().UTC()
			retained := s.Receipts[:0]
			for _, old := range s.Receipts {
				if !old.VerifiedAt.Before(now.Add(-8 * 24 * time.Hour)) {
					retained = append(retained, old)
				}
			}
			s.Receipts = retained
			if len(s.Receipts) >= maxReceipts {
				return errFull
			}
			if ctx.Err() != nil {
				// The next run reads the confirmed write again.
				return worse(outcome, &retryError{after: now, reason: retryTimeBudget})
			}
			s.Receipts = append(s.Receipts, deliveryReceipt{Operation: op.ID, Issue: r.Issue, Comment: r.Comment, VerifiedAt: now})
			state := s.Routes[op.Route]
			state.Issue = r.Issue
			state.Shown = op.State
			s.Routes[op.Route] = state
			s.Pending = slices.Delete(s.Pending, i, i+1)
			if err = session.Save(ctx, *s); err != nil {
				return err
			}
			continue
		}
		if op.Attempts >= 6 {
			skip(errQuarantined)
			continue
		}
		// Leave new writes to the next run; sent writes of other routes are
		// still confirmed.
		if !p.canStartWrite(ctx) {
			skip(&retryError{after: now, reason: retryTimeBudget})
			continue
		}
		// Issue binding comes only from a prior verified receipt in this journal.
		op.Issue = s.Routes[op.Route].Issue
		if op.Issue > 0 && op.State == "firing" {
			open, err := p.api.isOpen(ctx, op.Issue)
			if errors.Is(err, errQuarantined) {
				skip(errQuarantined)
				continue
			}
			if err != nil {
				global, deferred := p.deferOperation(ctx, session, err, s, i)
				if global {
					return worse(outcome, deferred)
				}
				skip(deferred)
				continue
			}
			if !open {
				op.Issue = 0
			}
		}
		if op.Issue == 0 && op.State != "firing" {
			skip(errQuarantined)
			continue
		}
		if err := p.api.verify(ctx); err != nil {
			return worse(outcome, p.deferRead(ctx, session, err, s, i))
		}
		now = p.now().UTC()
		day := now.Format("2006-01-02")
		if s.AttemptDay != day {
			s.AttemptDay = day
			s.AttemptCount = 0
			for name, state := range s.Routes {
				state.Attempts = 0
				s.Routes[name] = state
			}
		}
		route := s.Routes[op.Route]
		// A retry obeys the share too: a refused recovery must not take the last
		// write. Without proof that the issue shows a condition, the run fails.
		if op.Issue > 0 && shareUsed(route.Attempts, op.State) && route.showsCondition() {
			held.routes = append(held.routes, op.Route)
			skip(&held)
			continue
		}
		if shareUsed(route.Attempts, op.State) || !budgetAllows(s, op) {
			skip(&retryError{after: now.Truncate(24 * time.Hour).Add(24 * time.Hour), reason: retryAllowance, route: op.Route})
			continue
		}
		if !p.canStartWrite(ctx) {
			skip(&retryError{after: now, reason: retryTimeBudget})
			continue
		}
		op.Sent = true
		op.Attempts++
		route.Attempts++
		s.Pending[i] = op
		s.Routes[op.Route] = route
		s.AttemptCount++
		// A crash at any point after this commit is an ambiguous write, never
		// permission to repeat a POST. The next run reconciles its exact marker.
		if err := session.Save(ctx, *s); err != nil {
			return err
		}
		// Remote persistence may wait across midnight, uncertainty expiry or
		// cancellation. A saved intent never authorizes crossing those bounds.
		now = p.now().UTC()
		if ctx.Err() != nil {
			// Not reached at the deadline: the reserve outlasts the save. A
			// cancelled run leaves an intent the next run must reconcile.
			return worse(outcome, errAmbiguous)
		}
		if now.Sub(op.CreatedAt) > 7*24*time.Hour {
			return worse(outcome, errQuarantined)
		}
		if now.Format("2006-01-02") != day {
			op.Sent = false
			op.RetryAt = now.Add(time.Minute)
			s.Pending[i] = op
			if session.Save(ctx, *s) != nil {
				return errStore
			}
			return worse(outcome, &retryError{after: op.RetryAt, reason: retryScheduled})
		}
		if err := p.api.write(ctx, op); err != nil {
			var retry *retryError
			if errors.As(err, &retry) {
				op.Sent = false
				op.RetryAt = retry.after
				s.Pending[i] = op
				if session.Save(ctx, *s) != nil {
					return errStore
				}
			}
			return worse(outcome, err)
		}
		// Even an HTTP201 is not a receipt until the bot-authored object is read.
	}
}

func (p *publisher) deferRead(ctx context.Context, session journalSession, err error, s *journal, i int) error {
	if errors.Is(err, errQuarantined) {
		return err
	}
	var retry *retryError
	if !errors.As(err, &retry) {
		retry = &retryError{after: p.now().UTC().Add(5 * time.Minute), reason: retryRead}
	}
	if ctx.Err() != nil {
		// The run ended mid-read. Nothing changed, so the next run retries.
		return retry
	}
	s.Pending[i].RetryAt = retry.after
	if session.Save(ctx, *s) != nil {
		return errStore
	}
	return retry
}

func lockStore(ctx context.Context, dir string) (func(), error) {
	if os.MkdirAll(dir, 0700) != nil {
		return nil, errStore
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errStore
	}
	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, errStore
	}
	lockInfo, err := f.Stat()
	if err != nil || !lockInfo.Mode().IsRegular() || lockInfo.Mode().Perm() != 0600 {
		_ = f.Close()
		return nil, errStore
	}
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); _ = f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			_ = f.Close()
			return nil, errStore
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, errStore
		case <-deadline.C:
			_ = f.Close()
			return nil, errStore
		case <-time.After(20 * time.Millisecond):
		}
	}
}
func readJournal(dir string) (journal, error) {
	path := filepath.Join(dir, "state.json")
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		if _, markerErr := os.Lstat(filepath.Join(dir, "initialized")); !errors.Is(markerErr, os.ErrNotExist) {
			return journal{}, errStore
		}
		return journal{Version: 1, Routes: map[string]routeState{}}, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 128*1024 {
		return journal{}, errStore
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return journal{}, errStore
	}
	return decodeJournal(b)
}

func decodeJournal(b []byte) (journal, error) {
	var s journal
	if len(b) > 128*1024 {
		return journal{}, errStore
	}
	d := json.NewDecoder(strings.NewReader(string(b)))
	d.DisallowUnknownFields()
	if d.Decode(&s) != nil || !errors.Is(d.Decode(new(any)), io.EOF) || s.Version != 1 || s.Routes == nil || len(s.Routes) > len(routes) || len(s.Pending) > maxPending || len(s.Receipts) > maxReceipts || s.AttemptCount < 0 || s.AttemptCount > maxDailyAttempts {
		return journal{}, errStore
	}
	if s.AttemptDay != "" {
		if _, err := time.Parse("2006-01-02", s.AttemptDay); err != nil {
			return journal{}, errStore
		}
	} else if s.AttemptCount != 0 {
		return journal{}, errStore
	}
	// A journal written before routes had their own share has no route
	// attempts; it stays readable.
	routeAttempts := 0
	for name, r := range s.Routes {
		if _, ok := routes[name]; !ok || r.Issue < 0 || !validState(r.State) || r.Shown != "" && !validState(r.Shown) || r.ObservedAt.IsZero() || r.Attempts < 0 || r.Attempts > maxRouteAttempts {
			return journal{}, errStore
		}
		if r.Episode != "" && !validID(r.Episode) || r.Issue > 0 && r.Episode == "" || r.State == "firing" && r.Episode == "" {
			return journal{}, errStore
		}
		routeAttempts += r.Attempts
	}
	if routeAttempts > s.AttemptCount {
		return journal{}, errStore
	}
	ids := map[string]bool{}
	for _, r := range s.Receipts {
		if !validID(r.Operation) || r.Issue <= 0 || r.Comment < 0 || r.VerifiedAt.IsZero() || ids[r.Operation] {
			return journal{}, errStore
		}
		ids[r.Operation] = true
	}
	for _, op := range s.Pending {
		if _, ok := routes[op.Route]; !ok || !validID(op.ID) || !validID(op.Episode) || op.CreatedAt.IsZero() || op.Issue < 0 || op.Attempts < 0 || op.Attempts > 6 || ids[op.ID] || op.Episode != s.Routes[op.Route].Episode {
			return journal{}, errStore
		}
		ids[op.ID] = true
		if !validState(op.State) {
			return journal{}, errStore
		}
	}
	return s, nil
}

func validID(id string) bool {
	if len(id) != 32 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}
func validState(state string) bool {
	return state == "firing" || state == "healthy" || state == "unknown"
}
func saveJournal(dir string, s journal) (result error) {
	b, err := json.Marshal(s)
	if err != nil || len(b) > 128*1024 {
		return errStore
	}
	f, err := os.CreateTemp(dir, ".state-*")
	if err != nil {
		return errStore
	}
	name := f.Name()
	defer func() {
		if err := os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			result = errStore
		}
	}()
	if _, err = f.Write(b); err != nil {
		_ = f.Close()
		return errStore
	}
	if err = f.Sync(); err != nil {
		_ = f.Close()
		return errStore
	}
	if f.Close() != nil || os.Rename(name, filepath.Join(dir, "state.json")) != nil {
		return errStore
	}
	if ensureInitialized(dir) != nil {
		return errStore
	}
	d, err := os.Open(dir)
	if err != nil {
		return errStore
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	if syncErr != nil || closeErr != nil {
		return errStore
	}
	return nil
}

func ensureInitialized(dir string) (result error) {
	path := filepath.Join(dir, "initialized")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0600)
	if err == nil {
		if _, err = f.WriteString("v1\n"); err != nil {
			_ = f.Close()
			return errStore
		}
		if f.Sync() != nil {
			_ = f.Close()
			return errStore
		}
		if f.Close() != nil {
			return errStore
		}
		return nil
	}
	if !errors.Is(err, os.ErrExist) {
		return errStore
	}
	f, err = os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return errStore
	}
	defer func() {
		if f.Close() != nil {
			result = errStore
		}
	}()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() != 3 {
		return errStore
	}
	b, err := io.ReadAll(io.LimitReader(f, 4))
	if err != nil || string(b) != "v1\n" {
		return errStore
	}
	return nil
}
