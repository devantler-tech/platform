package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestJournalSeparatesSessionsAndKeepsRecords(t *testing.T) {
	const prefix = "account-deletion/v1/fictional/"
	const key = "/journal/" + prefix + "registration"
	const list = "/journal?list-type=2&prefix=" + prefix + "accounts/"
	stand := &journal{
		bucket: "journal", prefix: prefix, writer: "writer", reader: "reader", records: map[string][]byte{},
	}
	for _, step := range []struct {
		name, method, target, session, body string
		status                              int
		want                                string
	}{
		{"missing record", http.MethodGet, key, "reader", "", 404, "<Code>NoSuchKey</Code>"},
		{"reader write", http.MethodPut, key, "reader", "x", 403, "<Code>AccessDenied</Code>"},
		{"writer write", http.MethodPut, key, "writer", "first", 200, ""},
		{"second write", http.MethodPut, key, "writer", "second", 412, "<Code>PreconditionFailed</Code>"},
		{"unchanged record", http.MethodGet, key, "reader", "", 200, "first"},
		{"no accounts yet", http.MethodGet, list, "reader", "", 200, "<KeyCount>0</KeyCount>"},
		{"account", http.MethodPut, "/journal/" + prefix + "accounts/a/1-intent", "writer", "a", 200, ""},
		{"listed account", http.MethodGet, list, "reader", "", 200, "<Key>" + prefix + "accounts/a/1-intent</Key>"},
		{"delete", http.MethodDelete, key, "writer", "", 403, "<Code>AccessDenied</Code>"},
		{"unknown session", http.MethodGet, key, "other", "", 403, "<Code>AccessDenied</Code>"},
		{"other run", http.MethodGet, "/journal/account-deletion/v1/other/registration", "reader", "", 403, "<Code>AccessDenied</Code>"},
		{"whole bucket", http.MethodGet, "/journal?list-type=2", "reader", "", 403, "<Code>AccessDenied</Code>"},
		{"other bucket", http.MethodGet, "/control?list-type=2&prefix=" + prefix, "reader", "", 403, "<Code>AccessDenied</Code>"},
	} {
		request := httptest.NewRequest(step.method, step.target, strings.NewReader(step.body))
		request.Header.Set("X-Amz-Security-Token", step.session)
		if step.method == http.MethodPut {
			request.Header.Set("If-None-Match", "*")
		}
		response := httptest.NewRecorder()
		stand.ServeHTTP(response, request)
		if response.Code != step.status || !strings.Contains(response.Body.String(), step.want) {
			t.Fatalf("%s: got %d %q", step.name, response.Code, response.Body.String())
		}
	}
}
