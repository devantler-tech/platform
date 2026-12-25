package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestPairedFixtureStageImportsBothArchivesAndReadsTheActualPortalRole(t *testing.T) {
	for _, fault := range []string{
		"", "mismatched users", "replaced roster", "missing memberships", "foreign provider certificate",
		"missing broker credential", "replaced broker credential", "foreign broker callback",
		"missing guard authorities", "replaced guard authorities", "wrong guard control",
		"wrong guard address", "changed guard service", "runtime role cannot connect", "binding changed after first import",
	} {
		t.Run(fault, func(t *testing.T) {
			importFault, importRefusal := "", map[string]refusal{
				"runtime role cannot connect":        {"fixture-import-runtime-connect"},
				"binding changed after first import": {"fixture-archive-import"},
			}[fault]
			if importRefusal.phase != "" {
				importFault = fault
			}
			k, fixture, dir, writes := pairedImportFixture(t, importFault)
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
			var guardService object
			k.command = func(ctx context.Context, args []string, payload []byte) ([]byte, error) {
				switch strings.Join(args[3:], " ") {
				case "--namespace " + fixturePairedNamespace + " get pods -o json":
					return []byte(`{"items":[]}`), nil
				case "create -f - -o json":
					reserves++
					var expectedService object
					if err := json.Unmarshal(payload, &expectedService); err != nil {
						return nil, err
					}
					if str(expectedService, "metadata", "name") == "guard-restore" {
						spec := expectedService["spec"].(object)
						if str(expectedService, "metadata", "namespace") != fixturePairedNamespace || spec["type"] != "ClusterIP" {
							t.Fatal("the callback was not reserved as a private service in the held namespace")
						}
						address := "10.96.40.17"
						if fault == "wrong guard address" {
							address = "192.0.2.1"
						}
						spec["clusterIP"], spec["clusterIPs"], spec["ipFamilies"] = address, []any{address}, []any{"IPv4"}
						meta := expectedService["metadata"].(object)
						meta["uid"], meta["resourceVersion"] = "50000000-0000-4000-8000-000000000001", "800"
						guardService = expectedService
						response, err := json.Marshal(guardService)
						if fault == "changed guard service" {
							meta["resourceVersion"] = "801"
						}
						return response, err
					}
					return json.Marshal(object{"metadata": object{"uid": expected.IdentityService.UID}})
				case "--namespace " + fixturePairedNamespace + " get services guard-restore --ignore-not-found=true -o json":
					return json.Marshal(guardService)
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
			dex := pairedFixtureDexCredentials{
				ClientID:     "fixture-broker",
				ClientSecret: "fictional-client-secret-for-the-restore-test",
				Redirect:     "https://dex-restore." + fixturePairedNamespace + ".svc.cluster.local/callback",
			}
			if fault == "foreign broker callback" {
				dex.Redirect = "https://dex-restore.portal-recovery-9999.svc.cluster.local/callback"
			}
			dexPath := filepath.Join(dir, "dex-client.json")
			storePairedFixtureJSON(t, dexPath, dex)
			raw, err := os.ReadFile(dexPath)
			if err != nil {
				t.Fatal(err)
			}
			digest := sha256.Sum256(raw)
			if fault == "missing broker credential" {
				if err := os.Remove(dexPath); err != nil {
					t.Fatal(err)
				}
			}
			if fault == "replaced broker credential" {
				dex.ClientSecret += "-substituted"
				storePairedFixtureJSON(t, dexPath, dex)
			}
			guard := pairedFixtureGuardAuthorities{
				Reader: pairedFixtureGuardReader{
					Issuer:       "https://accounts-restore." + fixturePairedNamespace + ".svc.cluster.local",
					Organization: "503920", Instance: "129301", SigningKey: "fictional-signing-key",
					ReaderToken:  "fixture-reader-token-1",
					Registration: pairedFixtureGuardRegistration{TargetID: "765432", Endpoint: "https://guard-restore." + fixturePairedNamespace + ".svc.cluster.local/check"},
				},
				Writer: pairedFixtureGuardWriter{ControlID: "92034", Token: "fixture-writer-token-2"},
			}
			var sourceUsers pairedFixtureUsers
			if !readPairedRestoreInput(strings.NewReader(users), &sourceUsers) {
				t.Fatal("invalid fictional user test roster")
			}
			guard.Reader.Organization = sourceUsers.Organization
			guard.Writer.ControlID = sourceUsers.Users[1].ID
			if fault == "wrong guard control" {
				guard.Writer.ControlID = sourceUsers.Users[0].ID
			}
			guardPath := filepath.Join(dir, "guard-authorities.json")
			storePairedFixtureJSON(t, guardPath, guard)
			guardRaw, err := os.ReadFile(guardPath)
			if err != nil {
				t.Fatal(err)
			}
			if fault == "missing guard authorities" {
				if err := os.Remove(guardPath); err != nil {
					t.Fatal(err)
				}
			}
			if fault == "replaced guard authorities" {
				guard.Writer.Token += "-substituted"
				storePairedFixtureJSON(t, guardPath, guard)
			}
			receipt := pairedFixtureSourceReceipt{
				Run: fixturePairedRun, PortalSHA256: fixture.PortalSHA256, IdentitySHA256: fixture.IdentitySHA256,
				DexClientSHA256: hex.EncodeToString(digest[:]), GuardSHA256: pairedPolicyDigest(guardRaw), UsersSHA256: pairedPolicyDigest([]byte(users)),
			}
			if fault == "replaced roster" {
				replaced := strings.Replace(users, "2026-12-02T16:50:00Z", "2026-12-02T16:50:02Z", 1)
				if err := os.WriteFile(filepath.Join(dir, "users.json"), []byte(replaced), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			result, err := k.stagePairedFixtureImport(fixturePairedRun, dir, authority, receipt)
			if (err == nil) != (fault == "") || fault == "" &&
				(!result.Imported || result.Binding != expected || result.Source != receipt ||
					!pairedReplaySHA256.MatchString(result.IdentityMaterialSHA256) || result.Guard.Address != "10.96.40.17") {
				t.Fatalf("unexpected import readback: %+v, %v", result, err)
			}
			if importFault != "" {
				if !errors.Is(err, importRefusal) || reserves != 2 {
					t.Fatalf("the import refusal lost its phase: %v", err)
				}
				return
			}
			if fault != "" && fault != "missing memberships" {
				expectedReserve := 0
				if fault == "wrong guard address" || fault == "changed guard service" {
					expectedReserve = 2
				}
				if reserves != expectedReserve || len(*writes) != 0 {
					t.Fatal("unbound source identities changed the held fixture")
				}
				return
			}
			if reserves != 2 || !slices.Equal(*writes, []string{"portal", "portal connect", "zitadel"}) {
				t.Fatal("the verification did not reserve the held route, restore both archives and admit the portal login")
			}
		})
	}
}

func TestPairedFixtureStageRequiresItsVerifiedPublicationAndArchiveReceipt(t *testing.T) {
	for _, fault := range []string{"", "different run", "different source", "different image", "same archives", "wrong signer", "linked receipt", "missing broker digest", "missing guard digest", "missing roster digest"} {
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
				"portalSha256": strings.Repeat("4", 64), "identitySha256": strings.Repeat("5", 64),
				"dexClientSha256": strings.Repeat("6", 64), "guardSha256": strings.Repeat("7", 64), "usersSha256": strings.Repeat("8", 64)}
			switch fault {
			case "different run":
				receipt["run"] = "5679"
			case "different source":
				receipt["sourceRevision"] = strings.Repeat("6", 40)
			case "different image":
				receipt["image"] = release.Manifests
			case "same archives":
				receipt["portalSha256"] = receipt["identitySha256"]
			case "missing broker digest":
				delete(receipt, "dexClientSha256")
			case "missing guard digest":
				delete(receipt, "guardSha256")
			case "missing roster digest":
				delete(receipt, "usersSha256")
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
