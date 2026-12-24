package emailcredentials_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"filippo.io/age"
)

const (
	agentMailRotation        = "02021231231234567890abcd12345678"
	agentMailStageRole       = "email-agent-rotation-stage"
	agentMailPendingPath     = "/v1/secret/data/infrastructure/email/agent-rotation/pending/" + agentMailRotation
	agentMailFixturePassword = "app_fixture_replacement"
)

func TestAgentMailStageRequestSeparatesRecoveryAndHostRecipients(t *testing.T) {
	statName := "stat"
	if runtime.GOOS == "darwin" {
		statName = "gstat"
	}
	stat, err := exec.LookPath(statName)
	if err != nil {
		t.Skip("the stage request test requires GNU stat")
	}
	recovery, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	host, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Symlink(stat, filepath.Join(dir, "stat")); err != nil {
		t.Fatal(err)
	}
	identity := filepath.Join(dir, "receipt-identity")
	if err := os.WriteFile(identity, []byte(recovery.String()+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := exec.LookPath("age-keygen"); err != nil {
		keygen := "#!/bin/bash\n" +
			"[[ $# == 2 && \"$1\" == -y && \"$(cat \"$2\")\" == \"$FIXTURE_RECOVERY_KEY\" ]] || exit 1\n" +
			"printf '%s\\n' \"$FIXTURE_RECOVERY_RECIPIENT\"\n"
		if err := os.WriteFile(filepath.Join(dir, "age-keygen"), []byte(keygen), 0700); err != nil {
			t.Fatal(err)
		}
	}
	hostFingerprint := fmt.Sprintf("%x", sha256.Sum256([]byte(host.Recipient().String())))
	approval := fmt.Sprintf(`{"rotation":%q,"account":"a","predecessor":"old1","currentVersion":7,"recipientSha256":%q}`,
		agentMailRotation, hostFingerprint)
	approvalPath := filepath.Join(dir, "agent-rotation-approval.json")
	if err := os.WriteFile(approvalPath, []byte(approval), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "bash", "-c", `source "$1"; agent_custody_stage_request "$2"`,
		"stage-fixture", filepath.Join(repositoryRoot(), "scripts/agent-mail-custody-common.shlib"), dir)
	cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"FIXTURE_RECOVERY_KEY="+recovery.String(), "FIXTURE_RECOVERY_RECIPIENT="+recovery.Recipient().String())
	raw, err := cmd.Output()
	var request map[string]any
	if err != nil || json.Unmarshal(raw, &request) != nil || len(request) != 6 ||
		request["recoveryRecipient"] != recovery.Recipient().String() || request["rotation"] != agentMailRotation ||
		request["account"] != "a" || request["predecessor"] != "old1" || request["currentVersion"] != float64(7) ||
		request["address"] != "agents@devantler.tech" {
		t.Fatal("the native stage request must contain only the production recovery recipient and scoped identifiers")
	}
	after, err := os.ReadFile(approvalPath)
	if err != nil || string(after) != approval {
		t.Fatal("staging must preserve the separate host handoff fingerprint")
	}
}

func TestAgentMailCustodyPolicy(t *testing.T) {
	policy, role := readerPolicyAndRole(t, agentMailStageRole, agentMailStageRole)
	wantPolicy := `
		path "secret/data/infrastructure/email/agent-rotation/pending/+" {
			capabilities = ["create", "read"]
		}
		path "auth/token/revoke-self" {
			capabilities = ["update"]
		}
	`
	if !reflect.DeepEqual(strings.Fields(policy), strings.Fields(wantPolicy)) {
		t.Fatal("the staging identity must only create and verify pending credentials and revoke its session")
	}
	wantRole := map[string]any{
		"backend": "kubernetes", "roleName": agentMailStageRole, "audience": "vault",
		"boundServiceAccountNames": []any{agentMailStageRole}, "boundServiceAccountNamespaces": []any{"private-mail"},
		"tokenPolicies": []any{agentMailStageRole}, "tokenNoDefaultPolicy": true,
		"tokenTtl": 600, "tokenMaxTtl": 600,
	}
	if !reflect.DeepEqual(role, wantRole) {
		t.Fatal("the staging role must bind the exact private-mail workload and policy")
	}
}

func TestAgentMailCustodyStagesExactApproval(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the production custody helper requires a private Linux tmpfs")
	}
	private, err := os.MkdirTemp("/dev/shm", "agent-custody-test.")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(private); err != nil {
			t.Error("disposable custody test cleanup failed")
		}
	})
	approval := map[string]any{
		"rotation": agentMailRotation, "account": "agent", "predecessor": "old1",
		"currentVersion": 0, "recipientSha256": strings.Repeat("b", 64),
	}
	mailboxReceipt := map[string]any{
		"rotation": agentMailRotation, "account": "agent", "address": "agents@devantler.tech",
		"predecessor": "old1", "replacement": "new1", "password": agentMailFixturePassword,
	}
	pending := map[string]any{}
	for key, value := range mailboxReceipt {
		pending[key] = value
	}
	pending["currentVersion"] = float64(0)
	pending["recipientSha256"] = approval["recipientSha256"]
	for _, tt := range []struct {
		name, outcome, existing, race         string
		changeApproval, changeReceipt         map[string]any
		loseResponse, wrongPolicy, diskBacked bool
		writes                                int32
	}{
		{name: "create and read back", outcome: "MATCHED", writes: 1},
		{name: "recover after losing the create response", outcome: "MATCHED", writes: 1, loseResponse: true},
		{name: "retain exact existing record", outcome: "RETAINED", existing: "exact"},
		{name: "refuse existing credential for a different recipient", existing: "different"},
		{name: "refuse existing record with advanced version", existing: "version"},
		{name: "refuse competing create", race: "different", writes: 1},
		{name: "refuse wrong predecessor", changeApproval: map[string]any{"predecessor": "old2"}},
		{name: "refuse wrong mailbox", changeReceipt: map[string]any{"address": "other@example.test"}},
		{name: "refuse unapproved rotation", changeApproval: map[string]any{"rotation": strings.Repeat("f", 32)}},
		{name: "refuse expanded staging policy", wrongPolicy: true},
		{name: "refuse disk-backed input", diskBacked: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := filepath.Join(private, "request")
			if tt.diskBacked {
				dir = filepath.Join(t.TempDir(), "request")
				filesystem, err := exec.CommandContext(t.Context(), "stat", "-f", "-c", "%T", filepath.Dir(dir)).Output()
				if err != nil {
					t.Fatal("could not identify the filesystem for the refusal fixture")
				}
				if strings.TrimSpace(string(filesystem)) == "tmpfs" {
					t.Skip("the runner's default temporary directory is memory-backed")
				}
			}
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = os.RemoveAll(dir) }()
			write := func(name string, value, changes map[string]any) {
				t.Helper()
				data := map[string]any{}
				for key, item := range value {
					data[key] = item
				}
				for key, item := range changes {
					data[key] = item
				}
				raw, err := json.Marshal(data)
				if err != nil || os.WriteFile(filepath.Join(dir, name), raw, 0600) != nil {
					t.Fatal("write disposable private fixture")
				}
			}
			write("agent-rotation-approval.json", approval, tt.changeApproval)
			write("agent-rotation-receipt.json", mailboxReceipt, tt.changeReceipt)
			jwt := filepath.Join(dir, "jwt")
			if err := os.WriteFile(jwt, []byte("fixture-jwt"), 0600); err != nil {
				t.Fatal(err)
			}
			var writes, requests atomic.Int32
			var issued, revoked atomic.Bool
			var state atomic.Value
			state.Store(tt.existing)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/v1/auth/kubernetes/login":
					var login map[string]string
					if json.NewDecoder(r.Body).Decode(&login) != nil || login["role"] != agentMailStageRole || login["jwt"] != "fixture-jwt" {
						t.Error("the login did not use the exact workload role")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					policies := []string{agentMailStageRole}
					if tt.wrongPolicy {
						policies = append(policies, "unexpected")
					}
					issued.Store(true)
					_ = json.NewEncoder(w).Encode(map[string]any{"auth": map[string]any{"client_token": "fixture-token", "policies": policies}})
				case r.Header.Get("X-Vault-Token") != "fixture-token":
					t.Error("missing the narrow staging session")
					w.WriteHeader(http.StatusUnauthorized)
				case r.Method == http.MethodPost && r.URL.Path == "/v1/auth/token/revoke-self":
					revoked.Store(true)
					w.WriteHeader(http.StatusNoContent)
				case r.Method == http.MethodGet && r.URL.Path == agentMailPendingPath:
					record := state.Load().(string)
					if record == "" {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					data := map[string]any{}
					for key, value := range pending {
						data[key] = value
					}
					version := 1
					switch record {
					case "different":
						data["recipientSha256"] = strings.Repeat("c", 64)
					case "version":
						version = 2
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
						"data": data, "metadata": map[string]any{"version": version, "destroyed": false, "deletion_time": ""},
					}})
				case r.Method == http.MethodPost && r.URL.Path == agentMailPendingPath:
					writes.Add(1)
					var request struct {
						Options map[string]int
						Data    map[string]any
					}
					if json.NewDecoder(r.Body).Decode(&request) != nil || !reflect.DeepEqual(request.Options, map[string]int{"cas": 0}) ||
						!reflect.DeepEqual(request.Data, pending) {
						t.Error("the pending write did not bind the exact approval and credential with CAS zero")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if tt.race != "" {
						state.Store(tt.race)
						w.WriteHeader(http.StatusForbidden)
						return
					}
					state.Store("exact")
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
					t.Error("custody touched an operation outside the exact pending generation")
					w.WriteHeader(http.StatusForbidden)
				}
			}))
			defer server.Close()
			output, err := exec.CommandContext(t.Context(), "bash", filepath.Join(repositoryRoot(), "scripts/stage-agent-mail-custody.sh"),
				server.URL, jwt, dir).CombinedOutput()
			if (err == nil) != (tt.outcome != "") || writes.Load() != tt.writes ||
				strings.Contains(string(output), agentMailFixturePassword) || issued.Load() != revoked.Load() {
				t.Fatalf("unexpected custody check result, writes=%d error=%v", writes.Load(), err)
			}
			if tt.outcome != "" && strings.TrimSpace(string(output)) != "AGENT_MAIL_CUSTODY=PASS state="+tt.outcome {
				t.Fatal("custody output did not confirm the expected authoritative readback")
			}
			if (tt.changeApproval != nil || tt.changeReceipt != nil || tt.diskBacked) && requests.Load() != 0 {
				t.Fatal("bad private input reached the OpenBao endpoint")
			}
		})
	}
}
