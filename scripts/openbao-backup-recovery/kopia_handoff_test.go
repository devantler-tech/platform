package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestKopiaPasswordUsesTheVersionedVeleroRecord(t *testing.T) {
	t.Parallel()

	const valid = `{"data":{"data":{"password":"synthetic-repository-pass"},"metadata":{"version":1,"deletion_time":"","destroyed":false}}}`
	password, err := kopiaPasswordFromRecord([]byte(valid))
	if err != nil || string(password) != "synthetic-repository-pass" {
		t.Fatal("canonical versioned password was refused")
	}
	clear(password)
	for _, invalid := range []string{
		strings.ReplaceAll(valid, `"password"`, `"repository-password"`),
		strings.ReplaceAll(valid, `"password"`, `"Password"`),
		strings.ReplaceAll(valid, `"version":1`, `"version":0`),
		strings.ReplaceAll(valid, `"deletion_time":""`, `"deletion_time":"deleted"`),
		strings.ReplaceAll(valid, `,"deletion_time":""`, ""),
		strings.ReplaceAll(valid, `,"destroyed":false`, ""),
		strings.ReplaceAll(valid, `"destroyed":false`, `"destroyed":true`),
		strings.ReplaceAll(valid, `"password":"synthetic-repository-pass"`, `"password":"first","password":"second"`),
		strings.ReplaceAll(valid, `synthetic-repository-pass`, `synthetic\nsecret`),
	} {
		if got, err := kopiaPasswordFromRecord([]byte(invalid)); err == nil || got != nil {
			t.Fatal("invalid KV metadata or password was accepted")
		}
	}
}

func TestKopiaHandoffRefusesAnUnboundRaftSnapshotBeforeRestore(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	snapshot := filepath.Join(dir, "snapshot.snap")
	output := filepath.Join(dir, "kopia-password")
	if err := os.WriteFile(snapshot, []byte("synthetic archive"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "snapshot.sha256"), []byte(strings.Repeat("0", 64)), 0600); err != nil {
		t.Fatal(err)
	}
	var api baoAPI
	if err := api.recoverKopiaPassword(t.Context(), "", dir, snapshot, output); err != stageError("snapshot") {
		t.Fatal("unbound snapshot reached the native restore")
	}
	if _, err := os.Stat(output); !os.IsNotExist(err) {
		t.Fatal("refusal exposed a credential handoff")
	}
}
