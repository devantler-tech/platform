package main

import (
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
)

// The key Crossplane signs in with can read and change the kinds of objects the
// Settings in Git describe, and nothing else. It deletes nothing and changes no
// account: the server lets a key change an account only if the key itself holds
// all of the account's permissions, a mailbox's included.
func TestTheSettingsKeyFitsTheSettings(t *testing.T) {
	raw, err := os.ReadFile("../create-mail-settings-key.permissions.json")
	if err != nil {
		t.Fatal(err)
	}
	var key map[string]bool
	if err := json.Unmarshal(raw, &key); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"authenticate": true, "sysActionCreate": true, "actionReloadSettings": true}
	for _, path := range observedPaths(t) {
		var manifest struct {
			Spec struct {
				ForProvider struct {
					Object string         `json:"object"`
					Match  map[string]any `json:"match"`
				} `json:"forProvider"`
			} `json:"spec"`
		}
		load(t, path, &manifest)
		object := "sys" + manifest.Spec.ForProvider.Object
		want[object+"Get"] = true
		// A list has entries to find and add. Every other object exists once.
		if manifest.Spec.ForProvider.Match != nil {
			want[object+"Query"] = true
		}
		if object == "sysAccount" {
			continue
		}
		want[object+"Update"] = true
		if manifest.Spec.ForProvider.Match != nil {
			want[object+"Create"] = true
		}
	}
	if !maps.Equal(key, want) {
		t.Errorf("the key's permissions differ from what the Settings need:\n got %v\nwant %v",
			slices.Sorted(maps.Keys(key)), slices.Sorted(maps.Keys(want)))
	}
	for name := range key {
		if strings.HasSuffix(name, "Destroy") {
			t.Errorf("the key can delete: %s", name)
		}
	}
}
