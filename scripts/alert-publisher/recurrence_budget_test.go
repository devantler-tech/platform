package main

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRecurrencePublishesWithoutSpendingOtherRoutesReservations(t *testing.T) {
	ctx := context.Background()
	clock := time.Date(2026, 12, 18, 13, 0, 0, 0, time.UTC)
	store := &memoryJournal{}
	api := &fakeGitHub{}
	p := &publisher{api: api, store: store, now: func() time.Time { return clock }}
	flap := &flapper{fired: map[string]bool{}}
	const recurring = "cnpg-degraded"
	const waiting = "cnpg-backup"
	const nextRecurrence = "flux-reconciliation"
	busy := []string{recurring, waiting, "crossplane-sync", "stranded-volume-attach", nextRecurrence, "cronjob-failure"}
	quiet := slices.DeleteFunc(slices.Sorted(maps.Keys(routes)), func(name string) bool { return slices.Contains(busy, name) })
	ordinaryBoundary := ordinaryDailyAttempts - len(quiet)
	observe := func(names ...string) error { return p.runAll(ctx, flap.next(clock, names...)) }
	publish := func(names ...string) {
		t.Helper()
		if err := observe(names...); err != nil {
			t.Fatalf("publishing %v: %v", names, err)
		}
	}
	assertQuota := func(err error) {
		t.Helper()
		var quota *retryError
		if !errors.As(err, &quota) || quota.reason != retryAllowance {
			t.Fatalf("expected the local publication quota, got %v", err)
		}
	}

	// Give the recurring route an open issue from the prior UTC day. The busy
	// routes then fill the ordinary allowance left by the quiet routes' reservations.
	publish(recurring)
	priorWrites := api.writes
	clock = clock.AddDate(0, 0, 1)
	for range 2 {
		publish(busy...)
	}
	publish(recurring, waiting)
	s := journalOf(t, store)
	if api.writes-priorWrites != ordinaryBoundary || s.AttemptCount != ordinaryBoundary || len(s.Pending) != 0 {
		t.Fatalf("expected %d confirmed attempts with an empty outbox, got writes=%d attempts=%d pending=%d", ordinaryBoundary, api.writes-priorWrites, s.AttemptCount, len(s.Pending))
	}
	prior := s.Routes[recurring]
	if prior.Shown != "healthy" || s.Routes[nextRecurrence].Shown != "healthy" || s.Routes[waiting].Shown != "firing" {
		t.Fatal("fixture did not establish the confirmed recoveries and the waiting route's condition")
	}
	waitingIssue := s.Routes[waiting].Issue

	// At the ordinary quota, the older recovery still waits while a recurrence
	// can update its open issue without using any quiet route's reservation.
	assertQuota(observe(waiting))
	s = journalOf(t, store)
	if api.writes-priorWrites != ordinaryBoundary || len(s.Pending) != 1 || s.Pending[0].Route != waiting || s.Pending[0].State != "healthy" || s.Pending[0].Sent {
		t.Fatal("the recovery did not wait without attempting a write")
	}
	recovery := s.Pending[0]
	commentsBefore := len(api.comments)
	err := observe(recurring)
	assertQuota(err)
	if got := api.writes - priorWrites; got != ordinaryBoundary+1 {
		t.Fatalf("recurrence did not publish after %d attempts: got %d writes, outcome: %v", ordinaryBoundary, got, err)
	}
	if !strings.Contains(err.Error(), waiting) {
		t.Fatalf("quota diagnostic did not name the waiting route %s: %v", waiting, err)
	}
	s = journalOf(t, store)
	if len(s.Pending) != 1 || s.Pending[0] != recovery || s.Routes[recurring].Shown != "firing" || s.Routes[recurring].Attempts != prior.Attempts+1 {
		t.Fatal("the recurrence did not confirm one more attempt while leaving the recovery pending")
	}
	if len(api.comments) != commentsBefore+1 {
		t.Fatal("the recurrence did not add exactly one comment")
	}
	comment := api.comments[commentsBefore]
	confirmed := s.Receipts[len(s.Receipts)-1]
	if comment.Issue != prior.Issue || !strings.Contains(comment.Body, "actionable condition") ||
		confirmed.Comment != comment.ID || !strings.Contains(comment.Body, (operation{ID: confirmed.Operation}).marker()) {
		t.Fatal("the original issue does not show the confirmed recurrence marker")
	}

	// A new condition on the waiting route keeps its place behind its recovery.
	assertQuota(observe(waiting))
	s = journalOf(t, store)
	if len(s.Pending) != 2 || s.Pending[0] != recovery || s.Pending[1].Route != waiting || s.Pending[1].State != "firing" || s.Pending[1].Sent {
		t.Fatal("the waiting route lost its operation order")
	}
	waitingMarkers := []string{recovery.marker(), s.Pending[1].marker()}
	assertQuota(observe(quiet...))
	s = journalOf(t, store)
	for _, name := range quiet {
		state := s.Routes[name]
		if state.Attempts != 1 || state.Shown != "firing" || state.Issue == 0 {
			t.Fatalf("%s could not use its reserved first attempt", name)
		}
	}
	assertQuota(observe(nextRecurrence))
	s = journalOf(t, store)
	if got := api.writes - priorWrites; got != 33 || s.Routes[nextRecurrence].Shown != "healthy" {
		t.Fatalf("the daily bound did not hold: writes=%d, next recurrence shown=%q", got, s.Routes[nextRecurrence].Shown)
	}
	for name, state := range s.Routes {
		if state.Attempts > 8 {
			t.Fatalf("%s exceeded eight daily attempts: %d", name, state.Attempts)
		}
	}

	clock = clock.AddDate(0, 0, 1)
	commentsBefore = len(api.comments)
	if err := p.runAll(ctx, nil); err != nil {
		t.Fatalf("the next UTC day did not drain pending work: %v", err)
	}
	var waitingComments []remoteComment
	for _, c := range api.comments[commentsBefore:] {
		if c.Issue == waitingIssue {
			waitingComments = append(waitingComments, c)
		}
	}
	if len(waitingComments) != len(waitingMarkers) {
		t.Fatalf("waiting route published %d comments, want %d", len(waitingComments), len(waitingMarkers))
	}
	for i, marker := range waitingMarkers {
		if !strings.Contains(waitingComments[i].Body, marker) {
			t.Fatalf("waiting route changed its marker or operation order at comment %d", i+1)
		}
	}
}
