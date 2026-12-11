package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLockedCopyCredentialsAdmitOnlyTheOpenedPair covers the files the
// workflow opens from the locked copy into the private handoff.
func TestLockedCopyCredentialsAdmitOnlyTheOpenedPair(t *testing.T) {
	root := "s." + strings.Repeat("r", 24)
	unseal := strings.Repeat("u", 43) + "="
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, dir string)
		want    bool
	}{
		{"opened pair", func(*testing.T, string) {}, true},
		{"missing root token", func(t *testing.T, dir string) { removeOpened(t, dir, "root-token") }, false},
		{"missing unseal key", func(t *testing.T, dir string) { removeOpened(t, dir, "unseal-key") }, false},
		{"empty root token", func(t *testing.T, dir string) { writeOpened(t, dir, "root-token", "", 0600) }, false},
		{"empty unseal key", func(t *testing.T, dir string) { writeOpened(t, dir, "unseal-key", "", 0600) }, false},
		{"root token with a line break", func(t *testing.T, dir string) { writeOpened(t, dir, "root-token", root+"\n", 0600) }, false},
		{"unseal key with a line break", func(t *testing.T, dir string) { writeOpened(t, dir, "unseal-key", unseal+"\n", 0600) }, false},
		{"unseal key with leading space", func(t *testing.T, dir string) { writeOpened(t, dir, "unseal-key", " "+unseal, 0600) }, false},
		{"short root token", func(t *testing.T, dir string) { writeOpened(t, dir, "root-token", "s.short", 0600) }, false},
		{"root token outside its alphabet", func(t *testing.T, dir string) { writeOpened(t, dir, "root-token", root+"!", 0600) }, false},
		{"short unseal key", func(t *testing.T, dir string) { writeOpened(t, dir, "unseal-key", strings.Repeat("u", 31), 0600) }, false},
		{"unseal key outside its alphabet", func(t *testing.T, dir string) { writeOpened(t, dir, "unseal-key", unseal+"-", 0600) }, false},
		{"oversized unseal key", func(t *testing.T, dir string) { writeOpened(t, dir, "unseal-key", strings.Repeat("u", 513), 0600) }, false},
		{"both values in one file", func(t *testing.T, dir string) { writeOpened(t, dir, "unseal-key", unseal+root, 0600) }, false},
		{"JSON instead of the value", func(t *testing.T, dir string) {
			writeOpened(t, dir, "root-token", `{"root-token":"`+root+`"}`, 0600)
		}, false},
		{"shared root token", func(t *testing.T, dir string) { writeOpened(t, dir, "root-token", root, 0640) }, false},
		{"shared unseal key", func(t *testing.T, dir string) { writeOpened(t, dir, "unseal-key", unseal, 0604) }, false},
		{"linked unseal key", func(t *testing.T, dir string) {
			writeOpened(t, filepath.Join(dir, ".."), "elsewhere", unseal, 0600)
			removeOpened(t, dir, "unseal-key")
			if os.Symlink(filepath.Join(dir, "..", "elsewhere"), filepath.Join(dir, "unseal-key")) != nil {
				t.Fatal("could not link the fixture")
			}
		}, false},
		{"directory as root token", func(t *testing.T, dir string) {
			removeOpened(t, dir, "root-token")
			if os.Mkdir(filepath.Join(dir, "root-token"), 0700) != nil {
				t.Fatal("could not prepare the fixture")
			}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "handoff")
			if os.Mkdir(dir, 0700) != nil {
				t.Fatal("could not prepare the handoff")
			}
			writeOpened(t, dir, "root-token", root, 0600)
			writeOpened(t, dir, "unseal-key", unseal, 0600)
			tc.prepare(t, dir)
			got, err := lockedCopyCredentials(dir)
			if (err == nil) != tc.want {
				t.Fatalf("admitted=%v, want %v", err == nil, tc.want)
			}
			if tc.want && (got.Root != root || got.Unseal != unseal) {
				t.Fatal("the admitted pair differs from the opened files")
			}
			if !tc.want && (got.Root != "" || got.Unseal != "") {
				t.Fatal("a refused pair exposed a value")
			}
		})
	}
}

// TestLockedCopyIsTheOnlyRecoveryKeySource keeps the proof off the running
// service's own keys and off any backup archive of them.
func TestLockedCopyIsTheOnlyRecoveryKeySource(t *testing.T) {
	for _, object := range [][3]string{
		{"secret", "openbao", "openbao-unseal"},
		{"backups.velero.io", "velero", ""},
		{"backupstoragelocation.velero.io", "velero", "default"},
	} {
		if allowedRecoveryObject(object[0], object[1], object[2]) {
			t.Fatal("the proof may still read recovery keys from the cluster or a backup")
		}
	}
}

func writeOpened(t *testing.T, dir, name, value string, mode os.FileMode) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(value), 0600); err != nil {
		t.Fatal("could not write the fixture")
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal("could not set the fixture's mode")
	}
}

func removeOpened(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.Remove(filepath.Join(dir, name)); err != nil {
		t.Fatal("could not remove the fixture")
	}
}
