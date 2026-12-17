package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestScannerImageFilesAreUsableByNonRoot(t *testing.T) {
	build := t.TempDir()
	if err := os.WriteFile(filepath.Join(build, "bookkeeper"), []byte("fixture binary"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeScannerContext(build, []byte("fixture CA")); err != nil {
		t.Fatal(err)
	}
	for file, mode := range map[string]os.FileMode{"bookkeeper": 0o555, "ca-certificates.crt": 0o444} {
		info, err := os.Stat(filepath.Join(build, file))
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != mode {
			t.Fatalf("%s permissions = %o, want %o", file, got, mode)
		}
	}
}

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

func TestScannerFailure(t *testing.T) {
	const fallback = "sandbox scanner exited unsuccessfully"
	const denied = `{"level":"ERROR","msg":"stripe sync stopped","error":"could not read the Stripe balance ledger: HTTP 403"}`
	tests := map[string]struct {
		output string
		want   string
	}{
		"projected key": {
			`{"level":"ERROR","msg":"stripe sync refused: use a restricted Stripe key for the selected mode"}`,
			"sandbox scanner could not use the projected test key",
		},
		"provider refusal": {denied, "sandbox balance ledger request received a Stripe refusal"},
		"network": {
			`{"level":"ERROR","msg":"stripe sync stopped","error":"could not read the Stripe balance ledger"}`,
			"sandbox scanner could not reach the Stripe balance ledger",
		},
		"unrecognized private details": {
			`{"level":"ERROR","msg":"stripe sync stopped","error":"rk_test_fictional and other private output"}`,
			fallback,
		},
		"truncated output": {denied[:len(denied)-1], fallback},
		"oversized output": {denied + strings.Repeat(" ", 1024), fallback},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			if got := scannerFailure([]byte(tc.output), io.EOF).Error(); got != tc.want {
				t.Fatalf("diagnostic = %q, want %q", got, tc.want)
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
