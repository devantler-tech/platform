package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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
			wantError: "retired Secret is still present",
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

			err := verifyAbsent(t.Context(), server.Client(), server.URL, "flux-system", "ksail-registry-credentials")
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

func TestVerifyRetiredPullSecrets(t *testing.T) {
	const fluxAbsence = "Verified the retired Flux bootstrap pull Secret is absent.\n"
	const coachingAbsence = "Verified the retired AS Coaching pull Secret is absent.\n"
	tests := []struct {
		name           string
		fluxPresent    bool
		coachingStatus int
		coachingReply  string
		wantOutput     string
		wantError      string
	}{
		{
			name:           "reports both confirmed absences",
			coachingStatus: http.StatusNotFound,
			coachingReply:  `{"apiVersion":"v1","kind":"Status","reason":"NotFound","code":404,"details":{"kind":"secrets","name":"ghcr-auth"}}`,
			wantOutput:     fluxAbsence + coachingAbsence,
		},
		{
			name:           "reports the Coaching absence even if Flux is present",
			fluxPresent:    true,
			coachingStatus: http.StatusNotFound,
			coachingReply:  `{"apiVersion":"v1","kind":"Status","reason":"NotFound","code":404,"details":{"kind":"secrets","name":"ghcr-auth"}}`,
			wantOutput:     coachingAbsence,
			wantError:      "Flux bootstrap pull Secret: retired Secret is still present",
		},
		{
			name:           "reports the Flux absence even if Coaching is present",
			coachingStatus: http.StatusOK,
			coachingReply:  `{"apiVersion":"v1","kind":"Secret","data":{"sample":"synthetic-data"}}`,
			wantOutput:     fluxAbsence,
			wantError:      "AS Coaching pull Secret: retired Secret is still present",
		},
		{
			name:           "refuses a response about a different Coaching Secret",
			coachingStatus: http.StatusNotFound,
			coachingReply:  `{"apiVersion":"v1","kind":"Status","reason":"NotFound","code":404,"details":{"kind":"secrets","name":"ksail-registry-credentials"}}`,
			wantOutput:     fluxAbsence,
			wantError:      "AS Coaching pull Secret: metadata response did not confirm absence of the named Secret",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.Header.Get("Accept") != acceptMetadata {
					t.Errorf("expected a metadata-only GET, got %s with Accept %q", r.Method, r.Header.Get("Accept"))
				}
				switch r.URL.Path {
				case "/api/v1/namespaces/flux-system/secrets/ksail-registry-credentials":
					if tt.fluxPresent {
						w.WriteHeader(http.StatusOK)
						return
					}
					w.WriteHeader(http.StatusNotFound)
					_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"Status","reason":"NotFound","code":404,"details":{"kind":"secrets","name":"ksail-registry-credentials"}}`)
				case "/api/v1/namespaces/ascoachingogvaner/secrets/ghcr-auth":
					w.WriteHeader(tt.coachingStatus)
					_, _ = io.WriteString(w, tt.coachingReply)
				default:
					t.Errorf("unexpected request path %q", r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()

			var output bytes.Buffer
			err := verifyRetiredPullSecrets(t.Context(), server.Client(), server.URL, &output)
			if output.String() != tt.wantOutput {
				t.Fatalf("receipt = %q, want %q", output.String(), tt.wantOutput)
			}
			if tt.wantError == "" && err != nil {
				t.Fatalf("verify retired Secrets: %v", err)
			}
			if tt.wantError != "" && (err == nil || !strings.Contains(err.Error(), tt.wantError)) {
				t.Fatalf("verify retired Secrets returned %v, want %q", err, tt.wantError)
			}
		})
	}
}
