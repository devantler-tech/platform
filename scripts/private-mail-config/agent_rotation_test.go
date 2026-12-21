package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestAgentRotationStagesOnlyOnce(t *testing.T) {
	const (
		agent    = "a"
		address  = "agents@example.test"
		rotation = "8d92061472534224a979e8b6c27f0b52"
		previous = "old1"
		next     = "new1"
	)
	description := agentRotationDescription + rotation
	for _, tt := range []struct {
		name        string
		predecessor string
		ambiguous   bool
		lost        bool
		readbackErr bool
		partial     bool
		firstOK     bool
		secondOK    bool
		wantWrites  int
	}{
		{name: "one original inferred and same issuance reused", firstOK: true, secondOK: true, wantWrites: 1},
		{name: "recorded original among several credentials", predecessor: previous, ambiguous: true, firstOK: true, secondOK: true, wantWrites: 1},
		{name: "unknown original refused", predecessor: "absent"},
		{name: "ambiguous original refused", ambiguous: true},
		{name: "lost creation response cannot create again", predecessor: previous, lost: true, wantWrites: 1},
		{name: "retained receipt survives readback failure", readbackErr: true, secondOK: true, wantWrites: 1},
		{name: "incomplete app-password query is refused", partial: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			records := map[string]string{previous: "Existing agent credential"}
			if tt.ambiguous {
				records["other1"] = "Another credential"
			}
			var mutex sync.Mutex
			var writes int
			refuseReadback := tt.readbackErr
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
					json.Unmarshal(request.MethodCalls[0][2], &tag) != nil || args["accountId"] != agent {
					t.Error("credential request must target the managed agent account")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				var response map[string]any
				switch method {
				case "x:AppPassword/query":
					ids := make([]string, 0, len(records))
					for id := range records {
						ids = append(ids, id)
					}
					total := len(ids)
					if tt.partial {
						total++
					}
					response = map[string]any{"accountId": agent, "ids": ids, "total": total, "position": 0}
				case "x:AppPassword/get":
					ids, _ := args["ids"].([]any)
					if len(ids) != len(records) {
						t.Error("get must use the exact typed app-password inventory")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if writes == 1 && refuseReadback {
						refuseReadback = false
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					list := make([]map[string]string, 0, len(records))
					for _, value := range ids {
						id, _ := value.(string)
						label, ok := records[id]
						if !ok {
							t.Error("get included an ID outside the app-password inventory")
							w.WriteHeader(http.StatusBadRequest)
							return
						}
						list = append(list, map[string]string{"id": id, "description": label})
					}
					response = map[string]any{"accountId": agent, "list": list, "notFound": []string{}}
				case "x:AppPassword/set":
					create, _ := args["create"].(map[string]any)
					item, _ := create["agentRotation"].(map[string]any)
					permissions, _ := item["permissions"].(map[string]any)
					if len(args) != 2 || len(create) != 1 || item["description"] != description || permissions["@type"] != "Inherit" {
						t.Error("issuance must create one scoped app password without rewriting credentials")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					writes++
					records[next] = description
					if tt.lost {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					response = map[string]any{"accountId": agent, "created": map[string]any{
						"agentRotation": map[string]string{"id": next, "secret": "app_fixture_replacement"},
					}}
				default:
					t.Error("unexpected credential method")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"methodResponses": [][]any{{method, response, tag}}})
			}))
			defer server.Close()

			m := management{url: server.URL, client: server.Client()}
			request := agentRotationRequest{Rotation: rotation, Predecessor: tt.predecessor}
			first := m.enrollAgentRotation(t.Context(), dir, address, agent, request)
			second := m.enrollAgentRotation(t.Context(), dir, address, agent, request)
			if (first == nil) != tt.firstOK || (second == nil) != tt.secondOK {
				t.Fatal("unexpected staging or retry verdict")
			}
			mutex.Lock()
			defer mutex.Unlock()
			if writes != tt.wantWrites || records[previous] != "Existing agent credential" {
				t.Fatal("staging changed the predecessor or issued an unexpected replacement")
			}
			if tt.secondOK {
				output := filepath.Join(dir, agentRotationReceiptFile)
				info, err := os.Stat(output)
				if err != nil || info.Mode().Perm() != 0600 {
					t.Fatal("staged receipt must be private")
				}
				raw, err := privateInput(dir, agentRotationReceiptFile, 4096)
				var receipt agentRotationReceipt
				if err != nil || json.Unmarshal(raw, &receipt) != nil ||
					receipt.Rotation != rotation || receipt.Account != agent || receipt.Address != address ||
					receipt.Predecessor != previous || receipt.Replacement != next || receipt.Password != "app_fixture_replacement" {
					t.Fatal("receipt did not bind the exact credential and rotation")
				}
			}
		})
	}
}
