package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestMailVolumeRefusesToPublishAnUnverifiedRestore(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	linked := func(target string) error {
		return os.Symlink("/outside-the-restore", filepath.Join(target, "mail"))
	}
	regular := func(target string) error { return os.Mkdir(filepath.Join(target, "mail"), 0700) }
	receipt := mailVolumeReceipt{Schema: 1}
	proofCalls := 0
	refuse := func(context.Context, string) error {
		proofCalls++
		return errors.New("synthetic readback refusal")
	}
	for _, restore := range []func(string) error{linked, regular} {
		stage, err := commitMailVolume(t.Context(), dir, receipt, restore, refuse)
		if err == nil || stage != "volume_readback" {
			t.Fatal("an unsafe or unverified store was accepted")
		}
		if contents, err := os.ReadDir(dir); err != nil || len(contents) != 0 {
			t.Fatal("an unsuccessful attempt left its staging directory")
		}
	}
	if proofCalls != 1 {
		t.Fatal("the native reader was invoked on a link")
	}

	for _, name := range []string{incomingMailVolume, restoredMailVolume} {
		occupied := filepath.Join(dir, name)
		if err := os.WriteFile(occupied, []byte("belongs to an earlier attempt"), 0600); err != nil {
			t.Fatal(err)
		}
		stage, err := commitMailVolume(t.Context(), dir, receipt, regular, refuse)
		if err == nil || stage != "volume_occupied" || proofCalls != 1 {
			t.Fatal("a prior attempt did not hold the destination")
		}
		if contents, err := os.ReadFile(occupied); err != nil || string(contents) != "belongs to an earlier attempt" {
			t.Fatal("a prior attempt was modified")
		}
		if err := os.Remove(occupied); err != nil {
			t.Fatal(err)
		}
	}
}
