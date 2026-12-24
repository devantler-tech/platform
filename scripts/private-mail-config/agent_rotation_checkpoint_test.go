package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"filippo.io/age"
)

func TestRecoverableAgentRotation(t *testing.T) {
	const (
		account     = "a"
		address     = "agents@example.test"
		predecessor = "old1"
		rotation    = "8d92061472534224a979e8b6c27f0b52"
		password    = "app_fixture_replacement"
	)
	for _, tt := range []struct {
		name        string
		lost        bool
		foreign     bool
		duplicate   bool
		wrongSource bool
		wantCreates int
		wantDeletes int
	}{
		{name: "lost transfer after sealed issuance reuses the same credential", wantCreates: 1},
		{name: "lost native response reconciles only the attributed orphan", lost: true, wantCreates: 2, wantDeletes: 1},
		{name: "unrelated inventory change blocks rollback", lost: true, foreign: true, wantCreates: 1},
		{name: "ambiguous native label blocks rollback", lost: true, duplicate: true, wantCreates: 1},
		{name: "a different approved version cannot reuse the checkpoint", wrongSource: true, wantCreates: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			identity, err := age.GenerateHybridIdentity()
			if err != nil {
				t.Fatal(err)
			}
			dataDir, firstDir, secondDir := t.TempDir(), t.TempDir(), t.TempDir()
			records := map[string]string{predecessor: "Existing agent credential", "keep1": "Unrelated credential"}
			description := agentRotationDescription + rotation
			var creates, deletes int
			var lock sync.Mutex
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				lock.Lock()
				defer lock.Unlock()
				var request struct {
					MethodCalls [][]json.RawMessage `json:"methodCalls"`
				}
				var method, tag string
				var args map[string]any
				if json.NewDecoder(r.Body).Decode(&request) != nil || len(request.MethodCalls) != 1 || len(request.MethodCalls[0]) != 3 ||
					json.Unmarshal(request.MethodCalls[0][0], &method) != nil || json.Unmarshal(request.MethodCalls[0][1], &args) != nil ||
					json.Unmarshal(request.MethodCalls[0][2], &tag) != nil || args["accountId"] != account {
					http.Error(w, "unexpected account or method", http.StatusBadRequest)
					return
				}
				response := map[string]any{"accountId": account}
				switch method {
				case "x:AppPassword/query":
					ids := make([]string, 0, len(records))
					for id := range records {
						ids = append(ids, id)
					}
					slices.Sort(ids)
					response["ids"], response["total"], response["position"] = ids, len(ids), 0
				case "x:AppPassword/get":
					list := make([]map[string]string, 0, len(records))
					for id, label := range records {
						list = append(list, map[string]string{"id": id, "description": label})
					}
					response["list"], response["notFound"] = list, []string{}
				case "x:AppPassword/set":
					if destroying, ok := args["destroy"].([]any); ok {
						if len(destroying) != 1 || destroying[0] != "new1" || len(args) != 2 {
							t.Error("attempted to delete a credential outside the interrupted issuance")
							http.Error(w, "unexpected rollback", http.StatusBadRequest)
							return
						}
						deletes++
						delete(records, "new1")
						// Recover even when the native deletion succeeds but its reply is lost.
						http.Error(w, "lost response", http.StatusServiceUnavailable)
						return
					}
					creates++
					id := "new1"
					if creates > 1 {
						id = "new2"
					}
					records[id] = description
					if creates == 1 && tt.lost {
						if tt.foreign {
							records["new3"] = "Unrelated new credential"
						}
						if tt.duplicate {
							records["new3"] = description
						}
						http.Error(w, "lost response", http.StatusServiceUnavailable)
						return
					}
					response["created"] = map[string]any{"agentRotation": map[string]string{"id": id, "secret": password}}
				default:
					http.Error(w, "unexpected method", http.StatusBadRequest)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"methodResponses": [][]any{{method, response, tag}}})
			}))
			defer server.Close()

			m := management{url: server.URL, client: server.Client()}
			request := agentRotationApproval{
				Rotation: rotation, Address: address, Account: account, Predecessor: predecessor,
				CurrentVersion: 1, RecoveryRecipient: identity.Recipient().String(),
			}
			if err := m.enrollRecoverableAgentRotation(t.Context(), firstDir, dataDir, address, account, request); (err != nil) != tt.lost {
				t.Fatal("unexpected initial issuance verdict")
			}
			if tt.wrongSource {
				request.CurrentVersion++
			}
			err = m.enrollRecoverableAgentRotation(t.Context(), secondDir, dataDir, address, account, request)
			if (err != nil) != (tt.foreign || tt.duplicate || tt.wrongSource) {
				t.Fatal("unexpected recovery verdict")
			}
			lock.Lock()
			if creates != tt.wantCreates || deletes != tt.wantDeletes || records[predecessor] != "Existing agent credential" ||
				records["keep1"] != "Unrelated credential" {
				t.Error("recovery touched an existing credential or issued the wrong number of replacements")
			}
			lock.Unlock()

			data, readErr := os.ReadFile(filepath.Join(dataDir, ".agent-mail-rotation-"+rotation+".json"))
			if readErr != nil || bytes.Contains(data, []byte(password)) {
				t.Fatal("the checkpoint must persist without an unencrypted secret")
			}
			if err != nil {
				return
			}
			var sealed []byte
			raw, readErr := privateInput(secondDir, agentRotationSealedReceipt, 8192)
			if readErr != nil || json.Unmarshal(raw, &sealed) != nil {
				t.Fatal("could not load replayed ciphertext")
			}
			decoded, err := age.Decrypt(bytes.NewReader(sealed), identity)
			if err != nil {
				t.Fatal("could not decrypt replayed ciphertext")
			}
			wantID := "new1"
			if tt.lost {
				wantID = "new2"
			}
			var receipt agentRotationReceipt
			if json.NewDecoder(decoded).Decode(&receipt) != nil || receipt.Rotation != rotation || receipt.Address != address ||
				receipt.Account != account || receipt.Predecessor != predecessor || receipt.Replacement != wantID || receipt.Password != password {
				t.Fatal("replayed receipt is bound to the wrong issuance")
			}
			if ageBinary, err := exec.LookPath("age"); err == nil {
				identityPath := filepath.Join(t.TempDir(), "receipt-identity")
				if err := os.WriteFile(identityPath, []byte(identity.String()+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
				cmd := exec.CommandContext(t.Context(), ageBinary, "--decrypt", "--identity", identityPath)
				cmd.Stdin = bytes.NewReader(sealed)
				clearText, err := cmd.Output()
				var protectedRunnerReceipt agentRotationReceipt
				if err != nil || json.Unmarshal(clearText, &protectedRunnerReceipt) != nil || protectedRunnerReceipt != receipt {
					t.Fatal("the protected runner's Age CLI could not replay the native checkpoint")
				}
			}
			if !tt.lost {
				first, readErr := privateInput(firstDir, agentRotationSealedReceipt, 8192)
				if readErr != nil || !bytes.Equal(first, raw) {
					t.Fatal("transfer retry must retain the exact sealed receipt")
				}
			}
		})
	}
}
