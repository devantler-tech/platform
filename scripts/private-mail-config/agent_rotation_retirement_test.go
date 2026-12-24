package main

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
)

func TestAgentRotationRetiresOnlyPromotedPredecessor(t *testing.T) {
	const (
		address = "agents@example.test"
		account = "a"
		oldID   = "p1"
		newID   = "p2"
		rotID   = "8d92061472534224a979e8b6c27f0b52"
	)
	description := agentRotationDescription + rotID
	for _, tt := range []struct {
		name        string
		change      func(*agentRotationRetirement, map[string]string)
		checkpoint  string
		setBehavior string
		wantSuccess bool
		wantWrites  int
	}{
		{name: "exact replacement", wantSuccess: true, wantWrites: 1},
		{name: "promoted replacement permits checkpoint cleanup", checkpoint: newID, wantSuccess: true, wantWrites: 1},
		{name: "wrong checkpoint replacement is retained", checkpoint: "p4"},
		{name: "failed native retirement retains checkpoint", checkpoint: newID, setBehavior: "noop", wantWrites: 1},
		{name: "first promotion", change: func(p *agentRotationRetirement, _ map[string]string) {
			p.PriorVersion, p.ActiveVersion = 0, 1
		}, wantSuccess: true, wantWrites: 1},
		{name: "lost reply with confirmed deletion", setBehavior: "lost", wantSuccess: true, wantWrites: 1},
		{name: "already retired", change: func(_ *agentRotationRetirement, m map[string]string) { delete(m, oldID) }, wantSuccess: true},
		{name: "different address", change: func(p *agentRotationRetirement, _ map[string]string) { p.Address = "other@example.test" }},
		{name: "different account", change: func(p *agentRotationRetirement, _ map[string]string) { p.Account = "b" }},
		{name: "stale version", change: func(p *agentRotationRetirement, _ map[string]string) { p.ActiveVersion += 2 }},
		{name: "same credential", change: func(p *agentRotationRetirement, _ map[string]string) { p.Predecessor = p.Replacement }},
		{name: "absent replacement", change: func(_ *agentRotationRetirement, m map[string]string) { delete(m, newID) }},
		{name: "wrong replacement label", change: func(_ *agentRotationRetirement, m map[string]string) { m[newID] = "Other rotation" }},
		{name: "ambiguous replacement", change: func(_ *agentRotationRetirement, m map[string]string) { m["p4"] = description }},
		{name: "no deletion despite acknowledgment", setBehavior: "noop", wantWrites: 1},
		{name: "unrelated mutation", setBehavior: "extra", wantWrites: 1},
		{name: "wrong deletion acknowledgment", setBehavior: "wrong", wantWrites: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			records := map[string]string{oldID: "Old credential", newID: description, "p3": "Unrelated credential"}
			ticket := agentRotationRetirement{
				Rotation: rotID, Address: address, Account: account, Predecessor: oldID, Replacement: newID,
				PriorVersion: 4, ActiveVersion: 5,
			}
			if tt.change != nil {
				tt.change(&ticket, records)
			}
			original := maps.Clone(records)
			var mutex sync.Mutex
			var writes int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mutex.Lock()
				defer mutex.Unlock()
				var request struct {
					MethodCalls [][]json.RawMessage `json:"methodCalls"`
				}
				var method, tag string
				var args map[string]any
				if json.NewDecoder(r.Body).Decode(&request) != nil || len(request.MethodCalls) != 1 || len(request.MethodCalls[0]) != 3 ||
					json.Unmarshal(request.MethodCalls[0][0], &method) != nil ||
					json.Unmarshal(request.MethodCalls[0][1], &args) != nil ||
					json.Unmarshal(request.MethodCalls[0][2], &tag) != nil || args["accountId"] != account {
					t.Error("credential request must target the managed agent account")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				response := map[string]any{"accountId": account}
				switch method {
				case "x:AppPassword/query":
					ids := make([]string, 0, len(records))
					for id := range records {
						ids = append(ids, id)
					}
					response["ids"], response["total"], response["position"] = ids, len(ids), 0
				case "x:AppPassword/get":
					list := make([]map[string]string, 0, len(records))
					for id, label := range records {
						list = append(list, map[string]string{"id": id, "description": label})
					}
					response["list"], response["notFound"] = list, []string{}
				case "x:AppPassword/set":
					if len(args) != 2 || !reflect.DeepEqual(args["destroy"], []any{oldID}) {
						t.Error("retirement must only destroy the exact predecessor")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					writes++
					if tt.setBehavior != "noop" {
						delete(records, oldID)
					}
					response["destroyed"] = []string{oldID}
					switch tt.setBehavior {
					case "lost":
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					case "extra":
						delete(records, "p3")
					case "wrong":
						response["destroyed"] = []string{"p3"}
					}
				default:
					t.Error("unexpected credential method")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"methodResponses": [][]any{{method, response, tag}}})
			}))
			defer server.Close()

			m := management{url: server.URL, client: server.Client()}
			dataDir := t.TempDir()
			checkpointPath := filepath.Join(dataDir, agentRotationCheckpointName(rotID))
			if tt.checkpoint != "" {
				checkpoint := agentRotationCheckpoint{
					agentRotationApproval: agentRotationApproval{Rotation: rotID, Address: address, Account: account,
						Predecessor: oldID, CurrentVersion: 4},
					Replacement: tt.checkpoint, Receipt: []byte("fixture ciphertext"),
				}
				if err := writeAgentRotationCheckpoint(checkpointPath, checkpoint, false); err != nil {
					t.Fatal(err)
				}
			}
			if err := m.retireAgentWithCheckpoint(t.Context(), dataDir, address, account, ticket); (err == nil) != tt.wantSuccess {
				t.Fatal("unexpected retirement verdict")
			}
			if tt.wantSuccess && m.retireAgentWithCheckpoint(t.Context(), dataDir, address, account, ticket) != nil {
				t.Fatal("the verified retirement must be retryable")
			}
			if tt.checkpoint != "" {
				_, err := os.Stat(checkpointPath)
				if tt.wantSuccess && !os.IsNotExist(err) || !tt.wantSuccess && err != nil {
					t.Fatal("the encrypted checkpoint should be removed only after verified retirement")
				}
			}
			mutex.Lock()
			defer mutex.Unlock()
			if writes != tt.wantWrites {
				t.Fatal("unexpected number of retirement writes")
			}
			if tt.wantSuccess {
				delete(original, oldID)
			}
			if (tt.wantSuccess || writes == 0) && !maps.Equal(records, original) {
				t.Fatal("retirement changed unrelated credentials")
			}
		})
	}
}
