package main

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRestoredSignInTLSBindsTheFixtureAuthorityAndPrivateListener(t *testing.T) {
	const service = "accounts-restore.portal-recovery-123.svc.cluster.local"
	ca, cert, key, err := generateFixtureServingTLS(service, "fixture test root")
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair([]byte(cert), []byte(key))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Host != service || req.TLS.ServerName != service {
			t.Error("TLS and HTTP authority did not identify the fixture service")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	t.Cleanup(server.Close)
	foreignCA, _, _, err := generateFixtureServingTLS(service, "different fixture root")
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		host, root string
		want       bool
	}{
		{service, ca, true},
		{service, foreignCA, false},
		{"dex-restore.portal-recovery-123.svc.cluster.local", ca, false},
	} {
		route, err := restoredSignInTLSTransport(tt.host, server.Listener.Addr().String(), []byte(tt.root))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(route.CloseIdleConnections)
		session := &http.Client{Transport: restoredSignInRoutes{tt.host: route}}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+tt.host, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := session.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		if (err == nil && resp.StatusCode == http.StatusNoContent) != tt.want {
			t.Fatalf("fixture TLS success = %v, want %v", err == nil, tt.want)
		}
	}
}

func TestRestoredSignInRefusesRedirectsBeyondTheFixture(t *testing.T) {
	flow, err := restoredSignInOrigins("123")
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct{ method, address string }{
		{http.MethodGet, "https://accounts.example.test/ui/login"},
		{http.MethodGet, strings.Replace(flow.provider, "https:", "http:", 1)},
		{http.MethodGet, flow.provider + ":8443/ui/login"},
		{http.MethodPost, flow.broker + "/callback"},
	}
	for _, tt := range tests {
		req, err := http.NewRequestWithContext(t.Context(), tt.method, tt.address, nil)
		if err != nil {
			t.Fatal(err)
		}
		if flow.follow(req, nil) == nil {
			t.Fatal("an unbound redirect was accepted")
		}
	}
}
