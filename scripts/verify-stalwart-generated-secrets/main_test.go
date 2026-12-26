package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestVerifyRetiredCopies(t *testing.T) {
	const (
		admin      = "/api/v1/namespaces/private-mail/secrets/private-mail-generated-admin"
		maintainer = "/api/v1/namespaces/private-mail/secrets/private-mail-generated-maintainer"
		agent      = "/api/v1/namespaces/private-mail/secrets/private-mail-generated-agent"
	)
	for _, tt := range []struct {
		name      string
		status    int
		wrongName bool
		wantError string
	}{
		{name: "all absent", status: http.StatusNotFound},
		{name: "one still present", status: http.StatusOK, wantError: "credential copy is still present"},
		{name: "access refused", status: http.StatusForbidden, wantError: "metadata request returned HTTP 403"},
		{name: "metadata unavailable", status: http.StatusNotAcceptable, wantError: "metadata request returned HTTP 406"},
		{name: "unrelated not found", status: http.StatusNotFound, wrongName: true, wantError: "absence of the named credential copy could not be verified"},
		{name: "redirect not followed", status: http.StatusFound, wantError: "metadata request returned HTTP 302"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			requests := make(chan string, 4)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests <- r.URL.Path
				if r.Method != http.MethodGet || r.Header.Get("Accept") != "application/json;as=PartialObjectMetadata;g=meta.k8s.io;v=v1" {
					t.Errorf("unexpected metadata request %s %s", r.Method, r.URL.Path)
				}
				_, name, _ := strings.Cut(r.URL.Path, "/api/v1/namespaces/private-mail/secrets/")
				status := http.StatusNotFound
				if r.URL.Path == maintainer {
					status = tt.status
					if tt.wrongName {
						name = "unrelated"
					}
					if status == http.StatusFound {
						w.Header().Set("Location", "/unexpected")
					}
				}
				w.WriteHeader(status)
				if status == http.StatusNotFound {
					_, _ = fmt.Fprintf(w, `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"NotFound","code":404,"details":{"kind":"secrets","name":%q}}`, name)
				}
			}))
			defer server.Close()
			err := verifyRetiredCopies(t.Context(), server.Client(), server.URL)
			if tt.wantError == "" {
				if err != nil {
					t.Fatalf("verification failed: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("verification error = %v, want %q", err, tt.wantError)
			}
			close(requests)
			var paths []string
			for path := range requests {
				paths = append(paths, path)
			}
			if got, want := strings.Join(paths, ","), strings.Join([]string{admin, maintainer, agent}, ","); got != want {
				t.Errorf("requests = %q, want %q", got, want)
			}
		})
	}
}
