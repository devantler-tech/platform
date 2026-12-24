package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestPortalBookingEnrollmentExportsOnePrivateProjection(t *testing.T) {
	const owner, booking = "b", "c"
	start := time.Date(2026, 1, 19, 13, 5, 0, 0, time.UTC)
	for _, tc := range []struct {
		name              string
		existing          bool
		output            bool
		unverified        bool
		projectionFailure bool
		ambiguousDAV      bool
		lostReceipt       bool
		writeCount        int32
		firstStage        string
		retryStage        string
	}{
		{name: "one issuance and readback", writeCount: 1, firstStage: "staged"},
		{name: "do not replace an existing app credential", existing: true, firstStage: "untracked-credential"},
		{name: "do not replace an output file", output: true, firstStage: "output-preflight"},
		{name: "resume after unconfirmed receipt", unverified: true, writeCount: 1, firstStage: "credential-readback", retryStage: "staged"},
		{name: "resume after final projection is unavailable", projectionFailure: true, writeCount: 1, firstStage: "output-write", retryStage: "staged"},
		{name: "refuse multiple DAV collections", ambiguousDAV: true, firstStage: "calendar-discovery"},
		{name: "do not replace an issued credential with a lost receipt", lostReceipt: true, writeCount: 1, firstStage: "issuance", retryStage: "untracked-credential"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Chmod(dir, 0700); err != nil {
				t.Fatal(err)
			}
			output := filepath.Join(dir, "verification.json")
			if tc.output {
				if err := os.WriteFile(output, []byte("retained"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			var writes atomic.Int32
			var retry atomic.Bool
			var mu sync.Mutex
			var description string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if r.Method == "PROPFIND" {
					if r.URL.Path != "/dav/cal/portal-booking@example.test/" || r.Header.Get("Depth") != "1" {
						t.Error("DAV read did not limit discovery to the booking account")
					}
					w.WriteHeader(http.StatusMultiStatus)
					_, _ = io.WriteString(w, `<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav">
  <D:response><D:href>/dav/cal/portal-booking%40example.test/</D:href></D:response>
  <D:response><D:href>/dav/cal/portal-booking%40example.test/inbox/</D:href>
    <D:propstat><D:prop><D:resourcetype><D:collection/><C:schedule-inbox/></D:resourcetype></D:prop>
    <D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>
  <D:response><D:href>/dav/cal/portal-booking%40example.test/stored-calendar/</D:href>
    <D:propstat><D:prop><D:resourcetype><D:collection/><C:calendar/></D:resourcetype></D:prop>
    <D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`)
					if tc.ambiguousDAV {
						_, _ = io.WriteString(w, `<D:response><D:href>/dav/cal/portal-booking%40example.test/extra/</D:href>
  <D:propstat><D:prop><D:resourcetype><D:collection/><C:calendar/></D:resourcetype></D:prop>
  <D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`)
					}
					_, _ = io.WriteString(w, `</D:multistatus>`)
					return
				}
				var request struct {
					MethodCalls [][]json.RawMessage `json:"methodCalls"`
				}
				if json.NewDecoder(r.Body).Decode(&request) != nil || len(request.MethodCalls) != 1 || len(request.MethodCalls[0]) != 3 {
					t.Error("unexpected JMAP request")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				var method, tag string
				var args map[string]any
				if json.Unmarshal(request.MethodCalls[0][0], &method) != nil ||
					json.Unmarshal(request.MethodCalls[0][1], &args) != nil ||
					json.Unmarshal(request.MethodCalls[0][2], &tag) != nil {
					t.Error("invalid JMAP method call")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				var result map[string]any
				switch method {
				case "Calendar/get":
					result = map[string]any{"accountId": booking, "list": []any{map[string]any{"id": "d", "isDefault": true}}, "notFound": []any{}}
				case "x:AppPassword/get":
					list := []any{}
					if tc.existing {
						list = append(list, map[string]string{"id": "f", "description": "Existing credential"})
					}
					if writes.Load() != 0 && (!tc.unverified || retry.Load()) {
						list = append(list, map[string]string{"id": "e", "description": description})
					}
					if tc.projectionFailure && writes.Load() != 0 && !retry.Load() {
						if err := os.Mkdir(output, 0700); err != nil {
							t.Error(err)
						}
					}
					result = map[string]any{"accountId": booking, "list": list, "notFound": []any{}}
				case "x:AppPassword/set":
					if args["accountId"] != booking || len(args) != 2 {
						t.Error("the write must create a credential only for the booking account")
					}
					create, _ := args["create"].(map[string]any)
					portal, _ := create["portal"].(map[string]any)
					description, _ = portal["description"].(string)
					if prefix, ok := strings.CutPrefix(description, "Managed portal calendar connection "); !ok || len(prefix) != 26 {
						t.Error("issuance is missing its unique recovery label")
					}
					writes.Add(1)
					if tc.lostReceipt {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					result = map[string]any{"accountId": booking, "created": map[string]any{
						"portal": map[string]any{"id": "e", "secret": "app_fixture0000000000"},
					}}
				default:
					t.Error("unexpected JMAP operation")
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"methodResponses": [][]any{{method, result, tag}}})
			}))
			defer server.Close()
			m := management{client: server.Client(), url: server.URL}
			stage := m.enrollPortalBooking(t.Context(), dir, "stalwart.example.test", "example.test", owner, booking, start)
			if stage != tc.firstStage {
				t.Fatalf("first enrollment stage = %q, want %q", stage, tc.firstStage)
			}
			if tc.retryStage != "" {
				journal := filepath.Join(dir, bookingEnrollmentJournal)
				info, statErr := os.Stat(journal)
				if statErr != nil || info.Mode().Perm() != 0600 {
					t.Fatal("the pending attempt is missing its private journal")
				}
				if tc.projectionFailure {
					if err := os.Remove(output); err != nil {
						t.Fatal(err)
					}
				}
				retry.Store(true)
				stage = m.enrollPortalBooking(t.Context(), dir, "stalwart.example.test", "example.test", owner, booking, start)
				if stage != tc.retryStage {
					t.Fatalf("retry enrollment stage = %q, want %q", stage, tc.retryStage)
				}
			}
			if writes.Load() != tc.writeCount {
				t.Fatalf("credential writes = %d, want %d", writes.Load(), tc.writeCount)
			}
			raw, readErr := os.ReadFile(output)
			if tc.output {
				if string(raw) != "retained" || readErr != nil {
					t.Fatal("an existing private projection was changed")
				}
				return
			}
			if stage != "staged" {
				if !os.IsNotExist(readErr) {
					t.Fatal("failed enrollment exposed a projection")
				}
				return
			}
			info, statErr := os.Stat(output)
			var got map[string]string
			if statErr != nil || info.Mode().Perm() != 0600 || readErr != nil || json.Unmarshal(raw, &got) != nil ||
				len(got) != 8 || got["origin"] != "https://stalwart.example.test" ||
				got["ownedCalendar"] != "/dav/cal/portal-booking@example.test/stored-calendar/" ||
				got["accountId"] != booking || got["principalId"] != owner || got["username"] != "portal-booking@example.test" ||
				got["password"] != "app_fixture0000000000" || got["accessProofStart"] != "2026-01-19T13:05:00Z" ||
				got["accessProofEnd"] != "2026-01-19T13:20:00Z" {
				t.Fatal("the output is not the expected private projection")
			}
		})
	}
}
