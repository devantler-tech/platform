package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPairedFixtureRemovalRequiresTheExactReceiptAndMemberships(t *testing.T) {
	for _, test := range []struct {
		fault string
		reads int
	}{
		{reads: 1}, {fault: "different receipt"}, {fault: "unbound roster"}, {fault: "different release"},
		{fault: "unexpected memberships", reads: 1}, {fault: "replaced primary", reads: 1},
		{fault: "changed receipt after readback", reads: 1},
	} {
		t.Run(test.fault, func(t *testing.T) {
			f := newPairedReplayEvidenceFixture(t)
			dir := t.TempDir()
			usersDigest := writeGuardFixtureArchives(t, dir)
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = root.Close() })
			const primary = "portal-restore-1"
			binding := f.proof.Binding
			f.resources[portalKey]["status"].(object)["currentPrimary"] = primary
			meta := metadata(primary, fixturePairedNamespace, fixturePairedRun)
			meta["uid"] = brokerTestUID(72)
			labels := meta["labels"].(object)
			labels["cnpg.io/cluster"], labels["cnpg.io/instanceRole"] = "portal-restore", "primary"
			meta["ownerReferences"] = []any{object{"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster",
				"name": "portal-restore", "uid": binding.Portal.UID, "controller": true}}
			f.resources["pods/"+primary] = object{"apiVersion": "v1", "kind": "Pod", "metadata": meta,
				"status": object{"phase": "Running", "conditions": []any{object{"type": "Ready", "status": "True"}}}}
			input := pairedFixtureRemovalInput{
				Import: pairedFixtureImportReceipt{Imported: true, Binding: binding,
					Source: pairedFixtureSourceReceipt{Run: binding.Run, Image: f.proof.Image, UsersSHA256: usersDigest}},
				Replay: f.proof, Receipt: f.digest,
			}
			switch test.fault {
			case "different receipt":
				input.Receipt = strings.Repeat("c", 64)
			case "unbound roster":
				if err := os.WriteFile(filepath.Join(dir, "users.json"), []byte(pairedPortalFixtureUsers), 0o600); err != nil {
					t.Fatal(err)
				}
			case "different release":
				input.Import.Source.Image = "ghcr.io/devantler-tech/business-site@sha256:" + strings.Repeat("c", 64)
			}
			readbacks := 0
			observe := f.client.command
			f.client.command = func(ctx context.Context, args []string, payload []byte) ([]byte, error) {
				if len(args) > 5 && args[5] == "exec" {
					readbacks++
					sql := string(payload)
					if args[4] != fixturePairedNamespace || args[6] != primary ||
						!strings.HasPrefix(sql, "BEGIN READ ONLY;\nSET LOCAL ROLE portal_runtime;\n") ||
						!strings.Contains(sql, "confirmed_at IS NOT NULL") ||
						!strings.Contains(sql, "provider_organization = '342342342'") ||
						!strings.Contains(sql, "provider_created_at = '2026-12-02T16:50:00Z'") ||
						!strings.Contains(sql, "fictional-private") || !strings.Contains(sql, "fictional-shared") {
						t.Fatal("removal readback was not scoped to the expected restored workspace and account")
					}
					switch test.fault {
					case "unexpected memberships":
						return []byte("f\n"), nil
					case "replaced primary":
						meta["uid"] = brokerTestUID(73)
					case "changed receipt after readback":
						f.log = "unrelated result\n"
					}
					return []byte("t\n"), nil
				}
				return observe(ctx, args, payload)
			}
			err = f.client.verifyPairedFixtureRemoval(fixturePairedRun, input, root)
			if (err == nil) != (test.fault == "") || readbacks != test.reads {
				t.Fatalf("unexpected removal evidence: %v, %d portal reads", err, readbacks)
			}
		})
	}
}
