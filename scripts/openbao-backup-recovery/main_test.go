package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestSnapshotSelectionRejectsUnexaminedAndStaleEvidence fences real provider input.
func TestSnapshotSelectionRejectsUnexaminedAndStaleEvidence(t *testing.T) {
	start := time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC)
	end := start.Add(time.Minute)
	entry := snapshotObject{Key: snapshotPrefix + "openbao-20260102-030430.snap", ETag: `"` + strings.Repeat("a", 32) + `"`, Size: 123, LastModified: start.Add(40 * time.Second)}
	inventory, err := selectSnapshot([]snapshotObject{entry}, start, end, end)
	if err != nil || inventory.newest != entry || inventory.count != 1 || !inventory.oldest.Equal(start.Add(30*time.Second)) {
		t.Fatal("fresh listing did not report its inventory")
	}
	for name, modify := range map[string]func(*snapshotObject){
		"outside prefix": func(o *snapshotObject) { o.Key = "../other.snap" },
		"noncanonical":   func(o *snapshotObject) { o.Key = snapshotPrefix + "openbao-20260102-030430.25.snap" },
		"empty object":   func(o *snapshotObject) { o.Size = 0 },
		"oversize":       func(o *snapshotObject) { o.Size = maxSnapshotBytes + 1 },
		"missing ETag":   func(o *snapshotObject) { o.ETag = "" },
		"stale name":     func(o *snapshotObject) { o.Key = snapshotPrefix + "openbao-20250102-030430.snap" },
		"stale upload":   func(o *snapshotObject) { o.LastModified = start.Add(-time.Hour) },
		"future upload":  func(o *snapshotObject) { o.LastModified = end.Add(time.Hour) },
	} {
		t.Run(name, func(t *testing.T) {
			invalid := entry
			modify(&invalid)
			if got, err := selectSnapshot([]snapshotObject{invalid}, start, end, end); err == nil || got != (snapshotInventory{}) {
				t.Fatal("refused object reported inventory")
			}
		})
	}
	for _, invalid := range [][]snapshotObject{nil, {entry, entry}, make([]snapshotObject, 257)} {
		if got, err := selectSnapshot(invalid, start, end, end); err == nil || got != (snapshotInventory{}) {
			t.Fatal("refused listing reported inventory")
		}
	}
}

// TestRecordComparisonRequiresAllThreeCompleteValues rejects partial recovery.
func TestRecordComparisonRequiresAllThreeCompleteValues(t *testing.T) {
	expected := map[string]json.RawMessage{}
	for _, key := range credentialPaths {
		expected[key] = json.RawMessage(`{"username":"fixture","password":"` + strings.Repeat("s", 48) + `","extra":"retained"}`)
	}
	for _, tc := range []struct {
		name   string
		mutate func(map[string]json.RawMessage)
		want   bool
	}{
		{"complete", func(map[string]json.RawMessage) {}, true},
		{"missing record", func(v map[string]json.RawMessage) { delete(v, credentialPaths[0]) }, false},
		{"different password", func(v map[string]json.RawMessage) {
			v[credentialPaths[1]] = json.RawMessage(`{"username":"fixture","password":"` + strings.Repeat("d", 48) + `","extra":"retained"}`)
		}, false},
		{"lost extra field", func(v map[string]json.RawMessage) {
			v[credentialPaths[1]] = json.RawMessage(`{"username":"fixture","password":"` + strings.Repeat("s", 48) + `"}`)
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			actual := map[string]json.RawMessage{}
			for k, v := range expected {
				actual[k] = v
			}
			tc.mutate(actual)
			if recordsEqual(expected, actual) != tc.want {
				t.Fatal("incorrect complete-record verdict")
			}
		})
	}
}

// TestDeclaredPasswordOnlyRecordsCanBeVerified exercises the deployed seed schema.
func TestDeclaredPasswordOnlyRecordsCanBeVerified(t *testing.T) {
	expected := map[string]json.RawMessage{}
	for _, path := range credentialPaths {
		expected[path] = json.RawMessage(`{"password":"` + strings.Repeat("s", 48) + `"}`)
	}
	if !recordsEqual(expected, expected) {
		t.Fatal("the password-only records declared by Email PushSecrets cannot be verified")
	}
}

func TestOptionalCredentialUsernameMustRemainValid(t *testing.T) {
	for _, tc := range []struct {
		name     string
		username any
		want     bool
	}{
		{"valid", "fixture@example.test", true},
		{"empty", "", false},
		{"wrong type", 1, false},
		{"null", nil, false},
		{"malformed", "fixture\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(map[string]any{"password": strings.Repeat("s", 48), "username": tc.username})
			if err != nil {
				t.Fatal(err)
			}
			if _, valid := recordValue(raw); valid != tc.want {
				t.Fatal("optional credential metadata was accepted with the wrong type or shape")
			}
		})
	}
}

// TestPlaceholderCredentialsCannotCountAsRecovered rejects unseeded inputs.
func TestPlaceholderCredentialsCannotCountAsRecovered(t *testing.T) {
	for _, password := range []string{"", "REPLACE_AFTER_INIT", "short", strings.Repeat("s", 40) + "\n"} {
		raw, err := json.Marshal(map[string]string{"username": "fixture", "password": password})
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := recordValue(raw); ok {
			t.Fatal("unseeded or malformed credential counted as recovered")
		}
	}
}

// TestPrivateInputRefusesSymlinksAndOversizedFiles protects the sandbox handoff.
func TestPrivateInputRefusesSymlinksAndOversizedFiles(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "input")
	if err := os.WriteFile(file, []byte("synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := privateInput(file, 32); err != nil {
		t.Fatal("valid private input refused")
	}
	if _, err := privateInput(file, 2); err == nil {
		t.Fatal("oversized private input accepted")
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	if _, err := privateInput(link, 32); err == nil {
		t.Fatal("symlink accepted")
	}
}
