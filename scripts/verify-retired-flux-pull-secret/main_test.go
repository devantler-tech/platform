package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestVerifyAbsent(t *testing.T) {
	tests := []struct {
		name      string
		status    int
		body      string
		wantError string
	}{
		{
			name:   "exact Kubernetes not found",
			status: http.StatusNotFound,
			body:   `{"apiVersion":"v1","kind":"Status","reason":"NotFound","code":404,"details":{"kind":"secrets","name":"ksail-registry-credentials"}}`,
		},
		{
			name:      "present Secret response is discarded",
			status:    http.StatusOK,
			body:      `{"apiVersion":"v1","kind":"Secret","data":{"sample":"synthetic-data"}}`,
			wantError: "retired Flux bootstrap pull Secret is still present",
		},
		{
			name:      "access denied",
			status:    http.StatusForbidden,
			wantError: "retired Secret metadata request returned HTTP 403",
		},
		{
			name:      "metadata negotiation unavailable",
			status:    http.StatusNotAcceptable,
			wantError: "retired Secret metadata request returned HTTP 406",
		},
		{
			name:      "unrelated not found",
			status:    http.StatusNotFound,
			body:      `{"apiVersion":"v1","kind":"Status","reason":"NotFound","code":404,"details":{"kind":"secrets","name":"another-secret"}}`,
			wantError: "metadata response did not confirm absence of the named Secret",
		},
		{
			name:      "proxy not found",
			status:    http.StatusNotFound,
			body:      "<html>Not found</html>",
			wantError: "metadata response did not confirm absence of the named Secret",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.Method + " " + r.URL.Path; got != "GET /api/v1/namespaces/flux-system/secrets/ksail-registry-credentials" {
					t.Errorf("unexpected request %q", got)
				}
				if got := r.Header.Get("Accept"); got != "application/json;as=PartialObjectMetadata;g=meta.k8s.io;v=v1" {
					t.Errorf("unexpected Accept header %q", got)
				}
				w.WriteHeader(tt.status)
				if _, err := io.WriteString(w, tt.body); err != nil {
					t.Errorf("write fixture response: %v", err)
				}
			}))
			defer server.Close()

			err := verifyAbsent(t.Context(), server.Client(), server.URL)
			if tt.wantError == "" {
				if err != nil {
					t.Fatalf("verify absence: %v", err)
				}
			} else if err == nil || err.Error() != tt.wantError {
				t.Fatalf("verify absence returned %v, want %q", err, tt.wantError)
			}
		})
	}
}
