package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func TestOpenBaoAuditReplayPreservesTheExactOriginalPrefix(t *testing.T) {
	for _, scenario := range []struct {
		name string
		want bool
	}{
		{"exact", true}, {"later audit records", true}, {"mismatched bytes", false}, {"truncated", false},
		{"absent nested file", false}, {"source link", false}, {"replay link", false}, {"no recorded audit data", false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			root := t.TempDir()
			original := filepath.Join(root, "original")
			restored := filepath.Join(root, "restored")
			sourceFile := filepath.Join(original, "nested", "audit.log")
			restoredFile := filepath.Join(restored, "nested", "audit.log")
			for _, tree := range []string{original, restored} {
				if err := os.MkdirAll(filepath.Join(tree, "nested"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(filepath.Join(tree, "lost+found"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			const line = `{"type":"response","fixture":"private-test-data"}` + "\n"
			old, replay := line, line
			switch scenario.name {
			case "later audit records":
				replay += `{"type":"request","fixture":"appended-test-data"}` + "\n"
			case "mismatched bytes":
				replay = "X" + replay[1:]
			case "truncated":
				replay = replay[:len(replay)-1]
			case "no recorded audit data":
				old, replay = "", ""
			}
			for path, input := range map[string]string{sourceFile: old, restoredFile: replay} {
				if err := os.WriteFile(path, []byte(input), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			switch scenario.name {
			case "absent nested file":
				if err := os.Remove(restoredFile); err != nil {
					t.Fatal(err)
				}
			case "source link", "replay link":
				link, target := sourceFile, restoredFile
				if scenario.name == "replay link" {
					link, target = restoredFile, sourceFile
				}
				if err := os.Remove(link); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, link); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.CommandContext(t.Context(), "bash", "-c", `source "$1" && audit_replay_compare_tree "$2" "$3"`, "audit-replay",
				"./openbao_audit_replay_payload.sh", original, restored)
			if runtime.GOOS == "darwin" {
				stat, err := exec.LookPath("gstat")
				if err != nil {
					t.Fatal("GNU stat is required for the Linux reader fixture")
				}
				if err := os.Symlink(stat, filepath.Join(root, "stat")); err != nil {
					t.Fatal(err)
				}
				cmd.Env = append(os.Environ(), "PATH="+root+string(os.PathListSeparator)+os.Getenv("PATH"))
			}
			output, err := cmd.CombinedOutput()
			if (err == nil) != scenario.want || len(output) != 0 {
				t.Fatalf("comparison returned an unexpected result or exposed audit details: success=%t bytes=%d", err == nil, len(output))
			}
		})
	}
}

func TestOpenBaoAuditReplayProvesJournalReplayIsDisabledOnTheOriginal(t *testing.T) {
	const original = "32 10 8:16 / /audit-original ro,relatime - ext4 /dev/sdb ro,norecovery\n"
	const restored = "33 10 259:1 / /audit-restored ro,relatime shared:8 - ext4 /dev/nvme0n1 rw\n"
	for _, tt := range []struct {
		name, mounts string
		allowed      bool
	}{
		{"read-only original with no journal replay", original + restored, true},
		{"ext4 noload spelling", "32 10 8:16 / /audit-original ro - ext4 /dev/sdb noload,ro\n" + restored, true},
		{"read-only bind over writable original", "32 10 8:16 / /audit-original ro - ext4 /dev/sdb rw,norecovery\n" + restored, false},
		{"original could replay its journal", "32 10 8:16 / /audit-original ro - ext4 /dev/sdb ro\n" + restored, false},
		{"foreign original filesystem", "32 10 8:16 / /audit-original ro - xfs /dev/sdb ro,norecovery\n" + restored, false},
		{"writable restored bind", original + "33 10 259:1 / /audit-restored rw - ext4 /dev/nvme0n1 rw\n", false},
		{"stacked original mount", original + original + restored, false},
		{"nested original mount", original + restored + "34 32 8:17 / /audit-original/nested ro - ext4 /dev/sdb1 ro\n", false},
		{"original is a subdirectory", "32 10 8:16 /nested /audit-original ro - ext4 /dev/sdb ro,norecovery\n" + restored, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mountInfo := filepath.Join(t.TempDir(), "mountinfo")
			if err := os.WriteFile(mountInfo, []byte(tt.mounts), 0o600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), "bash", "-c", `source "$1" && audit_replay_verify_mounts "$2" /audit-original /audit-restored`,
				"audit-replay", "./openbao_audit_replay_payload.sh", mountInfo)
			output, err := cmd.CombinedOutput()
			if (err == nil) != tt.allowed || len(output) != 0 {
				t.Fatalf("mount proof returned an unexpected result or exposed mount metadata: success=%t bytes=%d", err == nil, len(output))
			}
		})
	}
}
