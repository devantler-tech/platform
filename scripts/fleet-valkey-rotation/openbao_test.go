package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestOpenBaoUsesWorkloadLoginAndRequiresExactVersion(t *testing.T) {
	t.Run("Valkey", func(t *testing.T) {
		assertOpenBaoRotationTarget(t, openBaoRole, cacheKVPath, passwordKey)
	})
	t.Run("MySQL", func(t *testing.T) {
		assertOpenBaoRotationTarget(t, mysqlBaoRole, mysqlKVPath, mysqlPasswordKey)
	})
}

func assertOpenBaoRotationTarget(t *testing.T, role, kvPath, secretKey string) {
	t.Helper()
	const roleToken = "fixture-short-lived-session"
	const workloadToken = "fixture-projected-identity"
	var writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == loginPath:
			var payload map[string]string
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload["role"] != role || payload["jwt"] != workloadToken || r.Header.Get("X-Vault-Token") != "" {
				t.Error("invalid workload login request")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_, _ = fmt.Fprintf(w, `{"auth":{"client_token":%q}}`, roleToken)
		case r.URL.Path == kvPath && r.Header.Get("X-Vault-Token") == roleToken:
			switch r.Method {
			case http.MethodGet:
				_, _ = fmt.Fprintf(w, `{"data":{"metadata":{"version":12},"data":{%q:"fixture-active","custom":"untouched"}}}`, secretKey)
			case http.MethodPost:
				writes.Add(1)
				var payload struct {
					Options map[string]int    `json:"options"`
					Values  map[string]string `json:"data"`
				}
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload.Values[secretKey] != "fixture-active" || payload.Values["custom"] != "untouched" {
					t.Error("write did not preserve the KV entry")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if payload.Options["cas"] != 12 {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = fmt.Fprint(w, `{"errors":["fixture sensitive error content"]}`)
					return
				}
				_, _ = fmt.Fprint(w, `{"data":{"version":13}}`)
			default:
				w.WriteHeader(http.StatusMethodNotAllowed)
			}
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer server.Close()
	store, err := openBaoLogin(t.Context(), server.Client(), server.URL, workloadToken, role, kvPath)
	if err != nil {
		t.Fatal(err)
	}
	current, err := store.read(t.Context())
	if err != nil || current.version != 12 || current.values[secretKey] != "fixture-active" {
		t.Fatalf("current revision was not loaded: %v", err)
	}
	if err := store.compareAndSet(t.Context(), current); err != nil {
		t.Fatal(err)
	}
	current.version--
	if err := store.compareAndSet(t.Context(), current); err == nil || !strings.Contains(err.Error(), "HTTP 400") || strings.Contains(err.Error(), "sensitive error content") {
		t.Fatalf("stale CAS write did not fail safely: %v", err)
	}
	current.version = 0
	if err := store.compareAndSet(t.Context(), current); err == nil || writes.Load() != 2 {
		t.Fatal("an absent version must never make an OpenBao update request")
	}
}
