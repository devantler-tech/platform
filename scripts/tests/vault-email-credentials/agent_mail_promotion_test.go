package emailcredentials_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
)

const (
	agentMailPromoteRole = "email-agent-rotation-promote"
	agentMailCurrentPath = "/v1/secret/data/infrastructure/email/agent-rotation/current"
)

func TestAgentMailPromotionPolicy(t *testing.T) {
	policy, role := readerPolicyAndRole(t, agentMailPromoteRole, agentMailPromoteRole)
	want := `
		path "secret/data/infrastructure/email/agent-rotation/pending/+" {
			capabilities = ["read"]
		}
		path "secret/data/infrastructure/email/agent-rotation/current" {
			capabilities = ["create", "read", "update"]
		}
		path "auth/token/revoke-self" {
			capabilities = ["update"]
		}
	`
	if !reflect.DeepEqual(strings.Fields(policy), strings.Fields(want)) {
		t.Fatal("promotion must only read pending credentials and write the active record")
	}
	wantRole := map[string]any{
		"backend": "kubernetes", "roleName": agentMailPromoteRole, "audience": "vault",
		"boundServiceAccountNames": []any{agentMailPromoteRole}, "boundServiceAccountNamespaces": []any{"private-mail"},
		"tokenPolicies": []any{agentMailPromoteRole}, "tokenNoDefaultPolicy": true,
		"tokenTtl": 600, "tokenMaxTtl": 600,
	}
	if !reflect.DeepEqual(role, wantRole) {
		t.Fatal("the promotion role must require its dedicated short-lived workload identity")
	}
}

func TestAgentMailPromotionGuardsTheActiveRecord(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the protected promotion helper requires a private Linux tmpfs")
	}
	dir, err := os.MkdirTemp("/dev/shm", "agent-promotion-test.")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error("disposable promotion test cleanup failed")
		}
	})
	verifier := filepath.Join(t.TempDir(), "verify")
	const verifyFixture = `#!/bin/bash
set -euo pipefail
[[ $# == 2 && "$1" == -verify-install-receipt ]]
jq -e '.rotation == "02021231231234567890abcd12345678"
  and .account == "agent" and .predecessor == "old1" and .replacement == "new1"
  and .pendingVersion == 1 and .replacementPassword == "app_fixture_replacement"
  and .producerRun == "49124556"
  and ((.receiptKeySha256 | length) == 64)' "$2" >/dev/null
jq -e '.signature == "fixture-proof"' >/dev/null
printf '%s\n' 'AGENT_MAIL_RECEIPT=PASS'
`
	if err := os.WriteFile(verifier, []byte(verifyFixture), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, failure, activeRecord          string
		prior, active                        int
		wrongPrior, wrongPending, wrongProof bool
		loseResponse, race                   bool
		writes                               int
	}{
		{name: "create first active record", writes: 1},
		{name: "replace the exact predecessor", prior: 3, active: 3, writes: 1},
		{name: "recover after interrupted response", prior: 3, active: 3, loseResponse: true, writes: 1},
		{name: "retry after committing the initial record", active: 1, activeRecord: "exact"},
		{name: "retry after committing the replacement", prior: 3, active: 4, activeRecord: "exact"},
		{name: "different receipt at the next version", prior: 3, active: 4, activeRecord: "different-receipt", failure: "current-version"},
		{name: "identical record in a later generation", prior: 3, active: 5, activeRecord: "exact", failure: "current-version"},
		{name: "different record at the next version", prior: 3, active: 4, failure: "current-version"},
		{name: "missing noninitial record", prior: 3, failure: "current-version"},
		{name: "current predecessor changed", prior: 3, active: 3, wrongPrior: true, failure: "current-version"},
		{name: "unapproved pending record", prior: 3, active: 3, wrongPending: true, failure: "pending"},
		{name: "failed host receipt", prior: 3, active: 3, wrongProof: true, failure: "host-receipt"},
		{name: "competing conditional write", prior: 3, active: 3, race: true, failure: "readback", writes: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			requestDir := filepath.Join(dir, "request")
			if err := os.Mkdir(requestDir, 0700); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.RemoveAll(requestDir); err != nil {
					t.Error("disposable request cleanup failed")
				}
			})
			recipient := strings.Repeat("b", 64)
			key := strings.Repeat("c", 64)
			sha := strings.Repeat("d", 40)
			approval := map[string]any{
				"rotation": agentMailRotation, "account": "agent", "predecessor": "old1", "currentVersion": tt.prior,
				"recipientSha256": recipient, "receiptKeySha256": key, "producerSha": sha, "producerRun": "49124556",
			}
			proof := map[string]any{"payload": "fixture-payload", "publicKey": "fixture-key", "signature": "fixture-proof"}
			if tt.wrongProof {
				proof["signature"] = "unrelated-proof"
			}
			for name, value := range map[string]any{"agent-rotation-promotion.json": approval, "agent-rotation-install-receipt.json": proof} {
				raw, err := json.Marshal(value)
				if err != nil || os.WriteFile(filepath.Join(requestDir, name), raw, 0600) != nil {
					t.Fatal("write a disposable promotion fixture")
				}
			}
			jwt := filepath.Join(requestDir, "jwt")
			if err := os.WriteFile(jwt, []byte("fixture-jwt"), 0600); err != nil {
				t.Fatal(err)
			}
			pending := map[string]any{
				"rotation": agentMailRotation, "account": "agent", "address": "agents@devantler.tech",
				"predecessor": "old1", "replacement": "new1", "currentVersion": tt.prior,
				"recipientSha256": recipient, "password": agentMailFixturePassword,
			}
			if tt.wrongPending {
				pending["recipientSha256"] = strings.Repeat("f", 64)
			}
			want := map[string]any{
				"rotation": agentMailRotation, "account": "agent", "address": "agents@devantler.tech",
				"predecessor": "old1", "replacement": "new1", "priorVersion": float64(tt.prior), "pendingVersion": float64(1),
				"recipientSha256": recipient, "receiptKeySha256": key, "producerSha": sha, "producerRun": "49124556",
				"password": agentMailFixturePassword, "installReceipt": proof,
			}
			active := map[string]any{"account": "agent", "address": "agents@devantler.tech", "replacement": "old1"}
			if tt.wrongPrior {
				active["replacement"] = "other1"
			}
			if tt.activeRecord != "" {
				for key, value := range want {
					active[key] = value
				}
				if tt.activeRecord == "different-receipt" {
					active["installReceipt"] = map[string]any{
						"payload": "other-payload", "publicKey": "fixture-key", "signature": "fixture-proof",
					}
				}
			}
			version, writes, reads, revoked := tt.active, 0, 0, false
			var mutex sync.Mutex
			readback := func(w http.ResponseWriter, version int, data map[string]any) {
				if version == 0 {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
					"data": data, "metadata": map[string]any{"version": version, "destroyed": false, "deletion_time": ""},
				}})
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mutex.Lock()
				defer mutex.Unlock()
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/v1/auth/kubernetes/login":
					var login map[string]string
					if json.NewDecoder(r.Body).Decode(&login) != nil || login["role"] != agentMailPromoteRole || login["jwt"] != "fixture-jwt" {
						t.Error("promotion did not use the exact workload role")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"auth": map[string]any{
						"client_token": "fixture-token", "policies": []string{agentMailPromoteRole},
					}})
				case r.Header.Get("X-Vault-Token") != "fixture-token":
					t.Error("missing the narrow promotion session")
					w.WriteHeader(http.StatusUnauthorized)
				case r.Method == http.MethodPost && r.URL.Path == "/v1/auth/token/revoke-self":
					revoked = true
					w.WriteHeader(http.StatusNoContent)
				case r.Method == http.MethodGet && r.URL.Path == agentMailPendingPath:
					readback(w, 1, pending)
				case r.Method == http.MethodGet && r.URL.Path == agentMailCurrentPath:
					reads++
					readback(w, version, active)
				case r.Method == http.MethodPost && r.URL.Path == agentMailCurrentPath:
					writes++
					var request struct {
						Options map[string]int
						Data    map[string]any
					}
					if json.NewDecoder(r.Body).Decode(&request) != nil || !reflect.DeepEqual(request.Options, map[string]int{"cas": tt.prior}) ||
						!reflect.DeepEqual(request.Data, want) {
						t.Error("the write did not conditionally persist the complete authorized credential and receipt")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					version++
					if tt.race {
						active = map[string]any{"account": "agent", "address": "agents@devantler.tech", "replacement": "different"}
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					active = request.Data
					if tt.loseResponse {
						connection, _, err := http.NewResponseController(w).Hijack()
						if err != nil {
							t.Error("could not simulate an interrupted write response")
							return
						}
						_ = connection.Close()
						return
					}
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Error("promotion touched a path outside its scope")
					w.WriteHeader(http.StatusForbidden)
				}
			}))
			defer server.Close()
			output, err := exec.CommandContext(t.Context(), "bash", filepath.Join(repositoryRoot(), "scripts/promote-agent-mail-custody.sh"),
				server.URL, jwt, requestDir, verifier).CombinedOutput()
			mutex.Lock()
			defer mutex.Unlock()
			wantStatus := "AGENT_MAIL_PROMOTION=PASS"
			if tt.failure != "" {
				wantStatus = "AGENT_MAIL_PROMOTION=UNVERIFIED stage=" + tt.failure
			}
			if (err == nil) != (tt.failure == "") || writes != tt.writes || !revoked || strings.TrimSpace(string(output)) != wantStatus {
				verdict := regexp.MustCompile(`^AGENT_MAIL_PROMOTION=(PASS|UNVERIFIED stage=[a-z-]+)\n$`).Find(output)
				t.Fatalf("unexpected promotion result, verdict=%q writes=%d error=%v", verdict, writes, err)
			}
			if (tt.wrongPending || tt.wrongProof) && reads != 0 {
				t.Fatal("a refused pending record or host receipt reached the active credential")
			}
			if tt.race && active["replacement"] != "different" {
				t.Fatal("promotion overwrote a competing credential")
			}
		})
	}
}
