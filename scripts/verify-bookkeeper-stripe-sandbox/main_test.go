package main

import (
	"encoding/json"
	"fmt"
	"testing"
)

func TestVerifySummary(t *testing.T) {
	tests := map[string]string{
		"one fee":       `{"level":"INFO","msg":"stripe sync finished","summary":{"eligible":1,"deferred":0,"drafted":0,"existing":0}}`,
		"no fixtures":   `{"level":"INFO","msg":"stripe sync finished","summary":{"eligible":0,"deferred":0,"drafted":0,"existing":0}}`,
		"unexpected":    `{"level":"INFO","msg":"stripe sync finished","summary":{"eligible":1,"deferred":1,"drafted":0,"existing":0}}`,
		"draft created": `{"level":"INFO","msg":"stripe sync finished","summary":{"eligible":1,"deferred":0,"drafted":1,"existing":0}}`,
		"missing count": `{"level":"INFO","msg":"stripe sync finished","summary":{"eligible":1,"deferred":0,"drafted":0}}`,
		"failed run":    `{"level":"ERROR","msg":"stripe sync stopped"}`,
	}
	for name, payload := range tests {
		t.Run(name, func(t *testing.T) {
			if got, want := verifySummary([]byte(payload)) == nil, name == "one fee"; got != want {
				t.Fatalf("receipt accepted = %v, want %v", got, want)
			}
		})
	}
}

func TestDecodeKey(t *testing.T) {
	const owner = "fixture-owner"
	tests := map[string]struct {
		key, uid string
		extra    bool
	}{
		"one sandbox key": {"rk_test_fixture", owner, false},
		"live key":        {"rk_live_fixture", owner, false},
		"full access key": {"sk_test_fixture", owner, false},
		"wrong owner":     {"rk_test_fixture", "different-owner", false},
		"extra property":  {"rk_test_fixture", owner, true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			data := map[string][]byte{keyName: []byte(tc.key)}
			if tc.extra {
				data["unrelated"] = []byte("fixture")
			}
			encoded, err := json.Marshal(data)
			if err != nil {
				t.Fatal(err)
			}
			payload := fmt.Sprintf(`{"metadata":{"ownerReferences":[{"apiVersion":"external-secrets.io/v1","kind":"ExternalSecret","name":%q,"uid":%q,"controller":true}]},"data":%s}`, projection, tc.uid, encoded)
			key, err := decodeKey([]byte(payload), owner)
			if name == "one sandbox key" {
				if err != nil || string(key) != tc.key {
					t.Fatal("the intended sandbox key was refused")
				}
			} else if err == nil || key != nil {
				t.Fatal("an unintended secret was accepted")
			}
		})
	}
}
