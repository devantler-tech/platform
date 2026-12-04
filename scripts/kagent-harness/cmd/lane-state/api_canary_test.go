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
