package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
)

func TestPortalBookingAvailabilityIsLimitedToSelectedCalendar(t *testing.T) {
	const owner, booking, selected, sibling = "b", "c", "d", "e"
	for _, tc := range []struct {
		name         string
		selectedACL  map[string]bool
		siblingACL   map[string]bool
		failSet      bool
		drift        bool
		inclusion    string
		unsubscribed bool
		writes       int32
		wantErr      bool
	}{
		{name: "grant free busy then read back", writes: 1},
		{name: "replay retained", selectedACL: map[string]bool{"mayReadFreeBusy": true, "mayReadItems": false}},
		{name: "existing write access", selectedACL: map[string]bool{"mayReadFreeBusy": true, "mayWriteAll": true}, wantErr: true},
		{name: "already shared another calendar", siblingACL: map[string]bool{"mayReadFreeBusy": true}, wantErr: true},
		{name: "owner excludes this calendar", inclusion: "none", wantErr: true},
		{name: "owner only includes events they attend", inclusion: "attending", wantErr: true},
		{name: "owner unsubscribed", unsubscribed: true, wantErr: true},
		{name: "calendar changed concurrently", failSet: true, writes: 1, wantErr: true},
		{name: "readback omitted intended grant", drift: true, writes: 1, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var writes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					MethodCalls [][]json.RawMessage `json:"methodCalls"`
					Using       []string            `json:"using"`
				}
				if r.Method != http.MethodPost || r.URL.Path != "/jmap" || json.NewDecoder(r.Body).Decode(&request) != nil ||
					len(request.MethodCalls) != 1 || len(request.MethodCalls[0]) != 3 ||
					!reflect.DeepEqual(request.Using, []string{"urn:ietf:params:jmap:core", "urn:ietf:params:jmap:calendars"}) {
					t.Error("unexpected calendar request")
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
				var result map[string]any
				switch method {
				case "Calendar/get":
					acl := tc.selectedACL
					if writes.Load() > 0 && !tc.drift {
						acl = map[string]bool{"mayReadFreeBusy": true, "mayReadItems": false, "mayWriteAll": false}
					}
					selectedWith := map[string]any{"unrelated-principal": map[string]bool{"mayReadItems": true}}
					if acl != nil {
						selectedWith[booking] = acl
					}
					var siblingWith any
					if tc.siblingACL != nil {
						siblingWith = map[string]any{booking: tc.siblingACL}
					}
					inclusion := tc.inclusion
					if inclusion == "" {
						inclusion = "all"
					}
					result = map[string]any{"accountId": owner, "state": "read-version", "notFound": []string{}, "list": []any{
						map[string]any{"id": selected, "shareWith": selectedWith, "includeInAvailability": inclusion, "isSubscribed": !tc.unsubscribed},
						map[string]any{"id": sibling, "shareWith": siblingWith},
					}}
				case "Calendar/set":
					writes.Add(1)
					want := map[string]any{"accountId": owner, "ifInState": "read-version", "update": map[string]any{
						selected: map[string]any{"shareWith/" + booking: map[string]any{"mayReadFreeBusy": true}},
					}}
					if !reflect.DeepEqual(args, want) {
						t.Error("write did not preserve the provider state and patch only the intended principal")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if tc.failSet {
						method, result = "error", map[string]any{"type": "stateMismatch"}
					} else {
						result = map[string]any{"accountId": owner, "updated": map[string]any{selected: nil}}
					}
				default:
					t.Error("unsupported calendar action")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"methodResponses": [][]any{{method, result, tag}}})
			}))
			defer server.Close()
			m := management{client: server.Client(), url: server.URL}
			err := m.reconcileBookingAvailability(t.Context(), owner, booking, selected)
			if (err != nil) != tc.wantErr || writes.Load() != tc.writes {
				t.Fatalf("unexpected result, writes=%d error=%v", writes.Load(), err)
			}
		})
	}
}
