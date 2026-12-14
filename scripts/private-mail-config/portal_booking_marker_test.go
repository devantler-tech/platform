package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestPortalBookingMarkerKeepsOneExactHistoricalEvent(t *testing.T) {
	const owner, calendar, eventID = "b", "c", "d"
	start := time.Date(2026, 1, 19, 13, 5, 0, 0, time.UTC)
	now := start.Add(time.Hour)
	for _, tc := range []struct {
		name        string
		initial     []string
		drift       bool
		failSet     bool
		dropWrite   bool
		future      bool
		cancelled   bool
		wantWrites  int
		wantFailure bool
	}{
		{name: "create and replay", wantWrites: 1},
		{name: "retain exact marker", initial: []string{eventID}},
		{name: "refuse cancelled marker", initial: []string{eventID}, cancelled: true, wantFailure: true},
		{name: "refuse wrong calendar", initial: []string{eventID}, drift: true, wantFailure: true},
		{name: "refuse ambiguous UID", initial: []string{eventID, "e"}, wantFailure: true},
		{name: "provider state changed", failSet: true, wantWrites: 1, wantFailure: true},
		{name: "create response without persisted marker", dropWrite: true, wantWrites: 1, wantFailure: true},
		{name: "refuse future marker", future: true, wantFailure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			ids := tc.initial
			var writes atomic.Int32
			event := map[string]any{
				"id": eventID, "uid": "portal-availability-proof@devantler.tech",
				"calendarIds": map[string]any{calendar: true}, "start": "2026-01-19T13:05:00",
				"duration": "PT15M", "timeZone": "Etc/UTC", "freeBusyStatus": "busy",
			}
			if tc.drift {
				event["calendarIds"] = map[string]any{"z": true}
			}
			if tc.cancelled {
				event["status"] = "cancelled"
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				var request struct {
					MethodCalls [][]json.RawMessage `json:"methodCalls"`
				}
				if r.Method != http.MethodPost || r.URL.Path != "/jmap" || json.NewDecoder(r.Body).Decode(&request) != nil ||
					len(request.MethodCalls) != 1 || len(request.MethodCalls[0]) != 3 {
					t.Error("unexpected JMAP request")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				var method, tag string
				var args map[string]any
				if json.Unmarshal(request.MethodCalls[0][0], &method) != nil ||
					json.Unmarshal(request.MethodCalls[0][1], &args) != nil ||
					json.Unmarshal(request.MethodCalls[0][2], &tag) != nil || args["accountId"] != owner {
					t.Error("request not bound to the calendar owner's account")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				response := map[string]any{"accountId": owner}
				switch method {
				case "CalendarEvent/query":
					if !reflect.DeepEqual(args["filter"], map[string]any{"uid": event["uid"]}) || args["limit"] != float64(2) {
						t.Error("query must request only this UID, including the duplicate case")
					}
					response["ids"] = append([]string{}, ids...)
				case "CalendarEvent/get":
					response["state"], response["notFound"] = "event-state", []string{}
					switch args := args["ids"]; {
					case reflect.DeepEqual(args, []any{}):
						response["list"] = []any{}
					case reflect.DeepEqual(args, []any{eventID}):
						response["list"] = []any{event}
					default:
						t.Error("must read only the identified event or collection state")
					}
				case "CalendarEvent/set":
					writes.Add(1)
					want := map[string]any{"accountId": owner, "ifInState": "event-state", "create": map[string]any{
						"proof": map[string]any{
							"@type": "Event", "uid": event["uid"], "title": "Portal availability check",
							"calendarIds": event["calendarIds"], "start": event["start"], "duration": event["duration"],
							"timeZone": event["timeZone"], "freeBusyStatus": event["freeBusyStatus"],
						},
					}}
					if !reflect.DeepEqual(args, want) {
						t.Error("must create only the proof event against the checked provider state")
					}
					if tc.failSet {
						method, response = "error", map[string]any{"type": "stateMismatch"}
					} else {
						response["created"] = map[string]any{"proof": map[string]any{"id": eventID}}
						if !tc.dropWrite {
							ids = []string{eventID}
						}
					}
				default:
					t.Error("unexpected JMAP calendar action")
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"methodResponses": [][]any{{method, response, tag}}})
			}))
			defer server.Close()
			m := management{client: server.Client(), url: server.URL}
			proofStart := start
			if tc.future {
				proofStart = now.Add(time.Second)
			}
			err := m.reconcileBookingMarker(t.Context(), owner, calendar, proofStart, now)
			if (err != nil) != tc.wantFailure || int(writes.Load()) != tc.wantWrites {
				t.Fatalf("unexpected result, writes=%d error=%v", writes.Load(), err)
			}
			if tc.wantFailure {
				return
			}
			if err := m.reconcileBookingMarker(t.Context(), owner, calendar, proofStart, now); err != nil || int(writes.Load()) != tc.wantWrites {
				t.Fatalf("replay changed the event, writes=%d error=%v", writes.Load(), err)
			}
		})
	}
}
