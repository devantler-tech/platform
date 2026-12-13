package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRustFSProbeRejectsAReplacementPodUnderTheSameName(t *testing.T) {
	const name = "rustfs-fixture"
	requested := benchmarkResource{Name: name, Namespace: rustFSNamespace, UID: rustFSFixtureUID(9)}
	for _, uid := range []int{9, 10} {
		c := client{context: "admin@prod", run: func(_ context.Context, payload []byte, program string, args ...string) ([]byte, error) {
			if payload != nil || program != "kubectl" || len(args) < 5 || args[2] != "get" || args[3] != "pod" || args[4] != name {
				t.Fatalf("unexpected native pod request: %s %v", program, args)
			}
			return json.Marshal(rustFSObject("v1", "Pod", rustFSNamespace, name, uid, nil, nil))
		}}
		if err := c.verifyRustFSProbePod(t.Context(), requested); (err == nil) != (uid == 9) {
			t.Fatalf("native probe accepted the wrong Pod identity: %v", err)
		}
	}
}

func TestRustFSReadinessRequiresTheNativeResponse(t *testing.T) {
	const exact = `{"ready":true}`
	padded := exact + strings.Repeat(" ", (16<<10)-len(exact))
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
		{"exactly at the body limit", http.StatusOK, padded, true},
		{"one byte over the body limit", http.StatusOK, padded + " ", false},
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
