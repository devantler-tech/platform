package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPairedFixtureStageImportsBothArchivesAndReadsTheActualPortalRole(t *testing.T) {
	for _, fault := range []string{"", "mismatched users", "missing memberships", "foreign provider certificate"} {
		t.Run(fault, func(t *testing.T) {
			k, fixture, dir, writes := pairedImportFixture(t, "")
			expected := fixture.Binding
			authority := pairedRestoreAuthority{NamespaceUID: expected.NamespaceUID, Policy: expected.Policy, Portal: expected.Portal, Identity: expected.Identity}
			users := pairedPortalFixtureUsers
			if fault != "mismatched users" {
				users = strings.ReplaceAll(users, "5678", fixturePairedRun)
			}
			if err := os.WriteFile(filepath.Join(dir, "users.json"), []byte(users), 0o600); err != nil {
				t.Fatal(err)
			}
			observe := k.command
			materialFault := ""
			if fault == "foreign provider certificate" {
				materialFault = "different hostname"
			}
			writeFixtureNativeIdentityMaterial(t, dir, fixturePairedRun, materialFault)
			reserves := 0
			k.command = func(ctx context.Context, args []string, payload []byte) ([]byte, error) {
				switch strings.Join(args[3:], " ") {
				case "--namespace " + fixturePairedNamespace + " get pods -o json":
					return []byte(`{"items":[]}`), nil
				case "create -f - -o json":
					reserves++
					return json.Marshal(object{"metadata": object{"uid": expected.IdentityService.UID}})
				}
				if len(args) > 5 && args[len(args)-1] == "--file=-" {
					if !strings.HasPrefix(string(payload), "BEGIN READ ONLY;\nSET LOCAL ROLE portal_runtime;\n") ||
						!strings.Contains(string(payload), "fictional-private") || !strings.Contains(string(payload), "fictional-shared") {
						t.Fatal("the restore readback did not use only the bound workspace probe under the real client role")
					}
					if fault == "missing memberships" {
						return []byte("f\n"), nil
					}
					return []byte("t\n"), nil
				}
				return observe(ctx, args, payload)
			}
			receipt := pairedFixtureSourceReceipt{Run: fixturePairedRun, PortalSHA256: fixture.PortalSHA256, IdentitySHA256: fixture.IdentitySHA256}
			result, err := k.stagePairedFixtureImport(fixturePairedRun, dir, authority, receipt)
			if (err == nil) != (fault == "") || fault == "" && result != expected {
				t.Fatalf("unexpected import readback: %+v, %v", result, err)
			}
			if fault == "mismatched users" || fault == "foreign provider certificate" {
				if reserves != 0 || len(*writes) != 0 {
					t.Fatal("unbound source identities changed the held fixture")
				}
				return
			}
			if reserves != 1 || len(*writes) != 2 {
				t.Fatal("the verification did not reserve the held route and restore both archives")
			}
		})
	}
}

func TestPairedFixtureStageRequiresItsVerifiedPublicationAndArchiveReceipt(t *testing.T) {
	for _, fault := range []string{"", "different run", "different source", "different image", "same archives", "wrong signer", "linked receipt"} {
		t.Run(fault, func(t *testing.T) {
			dir := t.TempDir()
			archives := filepath.Join(dir, "paired-fixture-archives")
			if err := os.Mkdir(archives, 0o700); err != nil {
				t.Fatal(err)
			}
			const run, version = "5678", "3.47.0"
			source := strings.Repeat("1", 40)
			image := "ghcr.io/devantler-tech/business-site@sha256:" + strings.Repeat("2", 64)
			release := pairedPublication{
				SourceRevision: source, Version: version, Image: image,
				Manifests: "ghcr.io/devantler-tech/business-site/manifests@sha256:" + strings.Repeat("3", 64),
				CIRunID:   "3467", PublicationRunID: "3468",
				Publisher: "https://github.com/devantler-tech/business-site/.github/workflows/publish-runtime.yaml@refs/tags/v3.47.0",
			}
			receipt := object{"run": run, "sourceRevision": source, "image": image,
				"portalSha256": strings.Repeat("4", 64), "identitySha256": strings.Repeat("5", 64)}
			switch fault {
			case "different run":
				receipt["run"] = "5679"
			case "different source":
				receipt["sourceRevision"] = strings.Repeat("6", 40)
			case "different image":
				receipt["image"] = release.Manifests
			case "same archives":
				receipt["portalSha256"] = receipt["identitySha256"]
			case "wrong signer":
				release.Publisher = "https://github.com/other-owner/business-site/.github/workflows/publish-runtime.yaml@refs/tags/v3.47.0"
			}
			storePairedFixtureJSON(t, filepath.Join(dir, "paired-publication.json"), release)
			receiptPath := filepath.Join(archives, "receipt.json")
			if fault == "linked receipt" {
				external := filepath.Join(t.TempDir(), "outside.json")
				storePairedFixtureJSON(t, external, receipt)
				if err := os.Symlink(external, receiptPath); err != nil {
					t.Fatal(err)
				}
			} else {
				storePairedFixtureJSON(t, receiptPath, receipt)
			}
			result, err := readPairedFixtureStage(dir, run, source, version)
			if (err == nil) != (fault == "") || fault == "" &&
				(result.PortalSHA256 != receipt["portalSha256"] || result.IdentitySHA256 != receipt["identitySha256"]) {
				t.Fatalf("unexpected receipt authority: %+v, %v", result, err)
			}
		})
	}
}

func storePairedFixtureJSON(t *testing.T, path string, value any) {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}
