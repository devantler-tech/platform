package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestReaderReadinessReopensALostForward(t *testing.T) {
	// Nobody listens on port 1, and no test server can be given it. A port that was
	// just closed could belong to another test by the time it is asked.
	const lost = "http://127.0.0.1:1"
	ready := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/healthz/ready" || r.Header.Get("Authorization") != "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer ready.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var firstClosed, reopened, secondClosed bool
	endpoint, stop, err := waitReaderReady(ctx, lost, func() { firstClosed = true },
		func(context.Context) (string, func(), error) {
			reopened = true
			return ready.URL, func() { secondClosed = true }, nil
		})
	if err != nil || endpoint != ready.URL || !firstClosed || !reopened || secondClosed {
		t.Fatalf("reader did not recover its forwarding stream: %v", err)
	}
	stop()
	if !secondClosed {
		t.Fatal("the caller could not release the ready forwarding stream")
	}
}

func TestForwardAddressAcceptsOnlyTheOwnedLoopbackPort(t *testing.T) {
	port, ok := forwardPort("Forwarding from 127.0.0.1:49152 -> 8080")
	if !ok || port != "49152" {
		t.Fatal("native ephemeral loopback listener was refused")
	}
	for _, line := range []string{"Forwarding from 0.0.0.0:49152 -> 8080", "Forwarding from 127.0.0.1:0 -> 8080", "Forwarding from 127.0.0.1:99999 -> 8080", "Forwarding from 127.0.0.1:49152 -> 25", "private output Forwarding from 127.0.0.1:49152 -> 8080"} {
		if _, ok := forwardPort(line); ok {
			t.Fatal("unowned or invalid forwarding endpoint was accepted")
		}
	}
}
func TestMailboxSessionMustPreserveTheOriginalAccount(t *testing.T) {
	data := []byte(`{"primaryAccounts":{"urn:ietf:params:jmap:mail":"company-account"},"accounts":{"company-account":{"isReadOnly":false}}}`)
	if account, err := sessionAccount(data, ""); err != nil || account != "company-account" {
		t.Fatal("writable original account was refused")
	}
	if _, err := sessionAccount(data, "another-account"); err == nil {
		t.Fatal("restored session changed account identity")
	}
	for _, data := range []string{`{}`, `{"primaryAccounts":{"urn:ietf:params:jmap:mail":"../foreign"}}`, `{"primaryAccounts":{"urn:ietf:params:jmap:mail":"company-account"},"accounts":{"company-account":{"isReadOnly":true}}}`} {
		if _, err := sessionAccount([]byte(data), ""); err == nil {
			t.Fatal("missing, foreign or readonly account was accepted")
		}
	}
}

// A real local HTTP server distinguishes readiness from successful transport.
// This probe must send no credential and never follow a server-selected URL.
func TestReaderHealthReportsStatusWithoutAuthenticationOrRedirects(t *testing.T) {
	for _, status := range []int{200, 401, 403, 503, 302} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			targetReads := 0
			target := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) { targetReads++ }))
			defer target.Close()
			source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.Path != "/healthz/ready" || r.Header.Get("Authorization") != "" {
					t.Error("probe sent an unexpected request or credential")
				}
				w.Header().Set("Location", target.URL)
				w.WriteHeader(status)
				_, _ = w.Write([]byte("private-health-canary"))
			}))
			defer source.Close()
			c, e := newMailboxClient(source.URL, "private-unused-credential")
			if e != nil {
				t.Fatal("local fixture refused")
			}
			got, e := readerHealth(context.Background(), c)
			if e != nil || got != status || targetReads != 0 {
				t.Fatal("health status was lost or redirect followed")
			}
		})
	}
}

func TestSourceSessionFailureReportsOnlyTheApprovedCategory(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   string
	}{
		{http.StatusUnauthorized, "private provider error", "source-session-unauthorized"},
		{http.StatusPaymentRequired, "private provider error", "source-session-second-factor"},
		{http.StatusForbidden, "private provider error", "source-session-forbidden"},
		{http.StatusNotFound, "private provider error", "source-session-not-found"},
		{http.StatusTemporaryRedirect, "private provider error", "source-session-http"},
		{http.StatusOK, "private provider error", "source-session-json"},
		{http.StatusOK, `{"accounts":{}}`, "source-session-account"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			client, err := newMailboxClient(server.URL, "fixture-only")
			if err != nil {
				t.Fatal(err)
			}
			if got := sourceSessionFailure(client.session(t.Context())); got != tc.want {
				t.Fatalf("unexpected session failure category: %q", got)
			}
		})
	}
}
