package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestAPICanaryWindow(t *testing.T) {
	first := time.Date(2026, 12, 4, 1, 0, 0, 0, time.UTC)
	schedule := "2026-12-04T01:00:00Z 2026-12-04T01:20:00Z"
	for _, test := range []struct {
		name     string
		schedule string
		at       time.Time
		slot     int
	}{
		{"first tick", schedule, first, 0},
		{"later startup", schedule, first.Add(time.Minute), 0},
		{"second tick", schedule, first.Add(20 * time.Minute), 1},
		{"before approval", schedule, first.Add(-time.Second), -1},
		{"first window ended", schedule, first.Add(apiCanaryWindow), -1},
		{"repeated next year", schedule, first.AddDate(1, 0, 0), -1},
		{"overlapping windows", "2026-12-04T01:00:00Z 2026-12-04T01:01:00Z", first, -1},
		{"non-minute start", "2026-12-04T01:00:01Z 2026-12-04T01:20:00Z", first, -1},
		{"third slot", schedule + " 2026-12-04T01:30:00Z", first, -1},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := newAPICanary(test.schedule, test.at)
			if test.slot < 0 {
				if err == nil {
					t.Fatal("expected the canary start to be rejected")
				}
				return
			}
			if err != nil || got.slot != test.slot {
				t.Fatalf("got %+v (%v), want slot %d", got, err, test.slot)
			}
		})
	}
}

func TestAPICanaryRejectsUnprovenInvocationBeforeAccessingState(t *testing.T) {
	first := time.Now().UTC().Truncate(time.Minute)
	t.Setenv("LANE_CLAUDE_API_CANARY_STARTS", first.Format(time.RFC3339)+" "+first.Add(20*time.Minute).Format(time.RFC3339))
	t.Setenv("LANE_CLAUDE_API_CANARY_SCHEDULE_ID", "019a4620-b570-4f70-8ca9-c4f3e51a0ce2")
	t.Setenv("KAGENT_SCHEDULED_INVOCATION", "")
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		http.Error(w, "unexpected access", http.StatusBadRequest)
	}))
	defer server.Close()
	err := run(context.Background(), server.URL, []string{"--claude-api-canary", "not-started"}, nil, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "verified scheduler invocation") {
		t.Errorf("run returned %v, want a scheduler admission failure", err)
	}
	if count := requests.Load(); count != 0 {
		t.Errorf("unproven invocation made %d state requests", count)
	}
}

func TestAPICanaryBindsProofToApprovedScheduleAndSlot(t *testing.T) {
	first := time.Date(2026, 12, 4, 1, 0, 0, 0, time.UTC)
	now := first.Add(time.Minute)
	const scheduleID = "019a4620-b570-4f70-8ca9-c4f3e51a0ce2"
	const executionID = "019a4620-b570-4f70-8ca9-c4f3e51a0ce1"
	second := first.Add(20 * time.Minute)
	canary, err := newAPICanary(first.Format(time.RFC3339)+" "+second.Format(time.RFC3339), now)
	if err != nil {
		t.Fatal(err)
	}
	proof := func(id, execID string, slot, deadline time.Time) string {
		return fmt.Sprintf(`{"scheduledRunId":%q,"executionId":%q,"scheduledTime":%q,"deadline":%q}`,
			id, execID, slot.Format(time.RFC3339Nano), deadline.Format(time.RFC3339Nano))
	}
	for _, test := range []struct {
		name       string
		configured string
		proof      string
		deadline   time.Time
	}{
		{"caps a later controller deadline at the approved window", scheduleID, proof(scheduleID, executionID, first, second), first.Add(apiCanaryWindow)},
		{"uses an earlier controller deadline", scheduleID, proof(scheduleID, executionID, first, first.Add(2*time.Minute)), first.Add(2 * time.Minute)},
		{"rejects the other occurrence", scheduleID, proof(scheduleID, executionID, second, second.Add(apiCanaryWindow)), time.Time{}},
		{"rejects the wrong schedule", scheduleID, proof("other", executionID, first, second), time.Time{}},
		{"rejects an unbound schedule", "", proof(scheduleID, executionID, first, second), time.Time{}},
		{"rejects expired execution", scheduleID, proof(scheduleID, executionID, first, now), time.Time{}},
		{"rejects missing execution ID", scheduleID, proof(scheduleID, "", first, second), time.Time{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := canary.invocationDeadline(test.proof, test.configured, now)
			if (err != nil) != test.deadline.IsZero() || !got.Equal(test.deadline) {
				t.Fatalf("got deadline %v and error %v, want deadline %v", got, err, test.deadline)
			}
		})
	}
}

func TestAPICanaryReservesEachSlotAndRequiresPriorReceipt(t *testing.T) {
	const token = "<approved-test-lease>"
	attempts := map[string]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, stateFolder+"claude-api-canary-attempt-") {
			http.Error(w, "unexpected path", http.StatusBadRequest)
			return
		}
		switch r.Method {
		case http.MethodGet:
			if attempts[r.URL.Path] == "" {
				http.NotFound(w, r)
			} else {
				_, _ = io.WriteString(w, attempts[r.URL.Path])
			}
		case http.MethodPut:
			if r.Header.Get("If") != "("+token+")" || r.Header.Get("If-None-Match") != "*" || attempts[r.URL.Path] != "" {
				http.Error(w, "unexpected reservation", http.StatusBadRequest)
				return
			}
			data, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, "unreadable reservation", http.StatusBadRequest)
				return
			}
			attempts[r.URL.Path] = string(data)
			w.WriteHeader(http.StatusCreated)
		default:
			http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
		}
	}))
	defer server.Close()
	store, err := newStore(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer store.client.CloseIdleConnections()
	lease := &stateLease{store: store, token: token}
	first := time.Date(2026, 12, 4, 1, 0, 0, 0, time.UTC)
	state := &apiCanary{starts: [2]time.Time{first, first.Add(20 * time.Minute)}}
	ctx := context.Background()
	workspace := t.TempDir()
	state.slot = 1
	if err := state.admit(ctx, lease, workspace); err == nil || !strings.Contains(err.Error(), "restore the first receipt") {
		t.Fatalf("second canary without state returned %v", err)
	}
	state.slot = 0
	if err := state.admit(ctx, lease, workspace); err != nil {
		t.Fatal(err)
	}
	if err := state.admit(ctx, lease, workspace); err == nil || !strings.Contains(err.Error(), "already attempted inference") {
		t.Fatalf("replayed first canary returned %v", err)
	}
	if err := state.saveReceipt(workspace); err != nil {
		t.Fatal(err)
	}
	state.slot = 1
	if err := state.admit(ctx, lease, workspace); err != nil {
		t.Fatal(err)
	}
	if err := state.admit(ctx, lease, workspace); err == nil || !strings.Contains(err.Error(), "already attempted inference") {
		t.Fatalf("replayed second canary returned %v", err)
	}
	if err := state.saveReceipt(workspace); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(workspace, apiCanaryReceipt))
	if err != nil || string(data) != "completed 2026-12-04T01:20:00Z\nrestored 2026-12-04T01:00:00Z\n" {
		t.Fatalf("unexpected receipt %q: %v", data, err)
	}
}

func TestAPICanaryRequiresItsFixedReply(t *testing.T) {
	tests := []struct {
		name   string
		reply  string
		usage  string
		isOkay bool
	}{
		{name: "approved model with output", reply: "CLAUDE_API_STATE_CANARY_OK", usage: `{"claude-opus-5-5":{"outputTokens":5}}`, isOkay: true},
		{name: "wrong reply", reply: "something else", usage: `{"claude-opus-5-5":{"outputTokens":5}}`},
		{name: "missing usage", reply: "CLAUDE_API_STATE_CANARY_OK", usage: `null`},
		{name: "wrong model", reply: "CLAUDE_API_STATE_CANARY_OK", usage: `{"claude-sonnet-5-5":{"outputTokens":5}}`},
		{name: "mixed models", reply: "CLAUDE_API_STATE_CANARY_OK", usage: `{"claude-opus-5-5":{"outputTokens":5},"claude-sonnet-5-5":{"outputTokens":1}}`},
		{name: "no output tokens", reply: "CLAUDE_API_STATE_CANARY_OK", usage: `{"claude-opus-5-5":{"inputTokens":1,"outputTokens":0}}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			terminal := []byte(fmt.Sprintf(`{"type":"result","subtype":"success","result":%q,"modelUsage":%s}`, test.reply, test.usage))
			if err := checkAPICanaryReply(terminal); (err == nil) != test.isOkay {
				t.Fatalf("checkAPICanaryReply returned %v, want success %t", err, test.isOkay)
			}
		})
	}
}
