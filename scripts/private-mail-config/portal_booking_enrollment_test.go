package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestPortalBookingEnrollmentExportsOnePrivateProjection(t *testing.T) {
	const owner, booking = "b", "c"
	start := time.Date(2026, 1, 19, 13, 5, 0, 0, time.UTC)
	for _, tc := range []struct {
		name        string
		existing    bool
		output      bool
		unverified  bool
		writeCount  int32
		wantSuccess bool
	}{
		{name: "one issuance and readback", writeCount: 1, wantSuccess: true},
		{name: "do not replace an existing app credential", existing: true},
		{name: "do not replace an output file", output: true},
		{name: "discard unconfirmed receipt", unverified: true, writeCount: 1},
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
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
				case "x:Calendar/get":
					result = map[string]any{"list": []any{map[string]any{"id": "singleton", "defaultHrefName": "default"}}, "notFound": []any{}}
				case "Calendar/get":
					result = map[string]any{"accountId": booking, "list": []any{map[string]any{"id": "d", "isDefault": true}}, "notFound": []any{}}
				case "x:AppPassword/get":
					list := []any{}
					if tc.existing || writes.Load() != 0 && !tc.unverified {
						list = append(list, map[string]string{"id": "e", "description": "Managed portal calendar connection"})
					}
					result = map[string]any{"accountId": booking, "list": list, "notFound": []any{}}
				case "x:AppPassword/set":
					writes.Add(1)
					if args["accountId"] != booking || len(args) != 2 {
						t.Error("the write must create a credential only for the booking account")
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
			err := m.enrollPortalBooking(t.Context(), dir, "stalwart.example.test", "example.test", owner, booking, start)
			if (err == nil) != tc.wantSuccess || writes.Load() != tc.writeCount {
				t.Fatalf("unexpected result, writes=%d error=%v", writes.Load(), err)
			}
			raw, readErr := os.ReadFile(output)
			if tc.output {
				if string(raw) != "retained" || readErr != nil {
					t.Fatal("an existing private projection was changed")
				}
				return
			}
			if !tc.wantSuccess {
				if !os.IsNotExist(readErr) {
					t.Fatal("failed enrollment exposed a projection")
				}
				return
			}
			info, statErr := os.Stat(output)
			var got map[string]string
			if statErr != nil || info.Mode().Perm() != 0600 || readErr != nil || json.Unmarshal(raw, &got) != nil ||
				len(got) != 8 || got["origin"] != "https://stalwart.example.test" ||
				got["ownedCalendar"] != "/dav/cal/portal-booking@example.test/default/" ||
				got["accountId"] != booking || got["principalId"] != owner || got["username"] != "portal-booking@example.test" ||
				got["password"] != "app_fixture0000000000" || got["accessProofStart"] != "2026-01-19T13:05:00Z" ||
				got["accessProofEnd"] != "2026-01-19T13:20:00Z" {
				t.Fatal("the output is not the expected private projection")
			}
		})
	}
}
