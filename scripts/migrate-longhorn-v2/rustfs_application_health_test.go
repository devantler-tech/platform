package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRustFSReadinessRequiresTheNativeResponse(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		ready  bool
	}{
		{"ready", http.StatusOK, `{"ready":true,"details":{"storage":"ready"}}`, true},
		{"degraded", http.StatusServiceUnavailable, `{"ready":false}`, false},
		{"unready HTTP success", http.StatusOK, `{"ready":false}`, false},
		{"ambiguous readiness", http.StatusOK, `{"ready":false,"ready":true}`, false},
		{"wrong field case", http.StatusOK, `{"Ready":true}`, false},
		{"trailing data", http.StatusOK, `{"ready":true}{}`, false},
		{"login page", http.StatusOK, `<html>Login</html>`, false},
		{"redirect", http.StatusFound, `{"ready":true}`, false},
		{"oversized", http.StatusOK, `{"ready":true,"padding":"` + strings.Repeat("x", 17000) + `"}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.RequestURI() != "/health/ready" {
					t.Errorf("unexpected readiness request %s %s", r.Method, r.URL.RequestURI())
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if tt.status == http.StatusFound {
					w.Header().Set("Location", "/elsewhere")
				}
				w.WriteHeader(tt.status)
				_, _ = fmt.Fprint(w, tt.body)
			}))
			defer server.Close()
			if err := verifyRustFSReadinessHTTP(t.Context(), server.URL); (err == nil) != tt.ready {
				t.Fatalf("readiness result %v, want ready=%t", err, tt.ready)
			}
		})
	}
}
