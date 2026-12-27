package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestPairedFixtureImportUsesOnlyTheOwnedEmptyDestinations(t *testing.T) {
	k, input, dir, writes := pairedImportFixture(t, "")
	if err := k.importPairedFixture(fixturePairedRun, dir, input); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(*writes, []string{"portal", "portal connect", "zitadel"}) {
		t.Fatalf("unexpected archive imports: %v", *writes)
	}
}

func TestPairedFixtureImportRefusesStaleOrUntrustedInputs(t *testing.T) {
	for _, test := range []struct {
		fault  string
		writes int
		want   error
	}{
		{fault: "wrong archive digest"},
		{fault: "wrong archive format"},
		{fault: "nonempty identity database"},
		{fault: "missing runtime role"},
		{fault: "foreign primary"},
		{fault: "binding changed after first import", writes: 1},
		{fault: "runtime role cannot connect", writes: 2, want: refusal{"fixture-import-runtime-connect"}},
		{fault: "runtime grant fails", writes: 2, want: refusal{"fixture-import-runtime-connect"}},
	} {
		t.Run(test.fault, func(t *testing.T) {
			k, input, dir, writes := pairedImportFixture(t, test.fault)
			want := test.want
			if want == nil {
				want = errRefused
			}
			if err := k.importPairedFixture(fixturePairedRun, dir, input); !errors.Is(err, want) || len(*writes) != test.writes {
				t.Fatalf("unexpected import result: %v, %v", err, *writes)
			}
		})
	}
}

func pairedImportFixture(t *testing.T, fault string) (client, pairedFixtureImport, string, *[]string) {
	t.Helper()
	f := newPairedReplayEvidenceFixture(t)
	ns := fixturePairedNamespace
	dir := t.TempDir()
	data := map[string][]byte{"portal": []byte("PGDMPfixture portal archive"), "zitadel": []byte("PGDMPfictional identity archive")}
	if fault == "wrong archive format" {
		data["zitadel"] = []byte("this is not a custom archive")
	}
	digests := make(map[string]string)
	for name, file := range map[string]string{"portal": "portal.dump", "zitadel": "customer-identity.dump"} {
		raw := data[name]
		if err := os.WriteFile(filepath.Join(dir, file), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(raw)
		digests[name] = hex.EncodeToString(sum[:])
	}
	input := pairedFixtureImport{Binding: f.proof.Binding, PortalSHA256: digests["portal"], IdentitySHA256: digests["zitadel"]}
	if fault == "wrong archive digest" {
		input.IdentitySHA256 = strings.Repeat("3", 64)
	}
	pods := make(map[string]object)
	for index, name := range []string{"portal-restore", "identity-restore"} {
		pod := name + "-1"
		cluster := f.resources["clusters.postgresql.cnpg.io/"+name]
		cluster["status"].(object)["currentPrimary"] = pod
		uid := str(cluster, "metadata", "uid")
		if fault == "foreign primary" && name == "identity-restore" {
			uid = "10000000-0000-4000-8000-000000000009"
		}
		meta := metadata(pod, ns, fixturePairedRun)
		meta["uid"] = [...]string{"10000000-0000-4000-8000-000000000007", "10000000-0000-4000-8000-000000000008"}[index]
		meta["labels"].(object)["cnpg.io/cluster"] = name
		meta["labels"].(object)["cnpg.io/instanceRole"] = "primary"
		meta["ownerReferences"] = []object{{"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster", "name": name, "uid": uid, "controller": true}}
		pods[pod] = object{"apiVersion": "v1", "kind": "Pod", "metadata": meta,
			"status": object{"phase": "Running", "conditions": []object{{"type": "Ready", "status": "True"}}}}
	}
	var writes []string
	observe := f.client.command
	f.client.command = func(ctx context.Context, args []string, payload []byte) ([]byte, error) {
		if len(args) > 7 && args[3] == "--namespace" && args[4] == ns {
			pod := args[7]
			if args[5] == "get" && args[6] == "pods" && pods[pod] != nil {
				return json.Marshal(pods[pod])
			}
			if args[5] == "exec" {
				return pairedImportFixtureExec(t, f, fault, args[6:], payload, data, &writes)
			}
		}
		return observe(ctx, args, payload)
	}
	return f.client, input, dir, &writes
}

func pairedImportFixtureExec(t *testing.T, f *pairedReplayEvidenceFixture, fault string, args []string, payload []byte, data map[string][]byte, writes *[]string) ([]byte, error) {
	t.Helper()
	database := "portal"
	if strings.HasPrefix(args[0], "identity-restore-") {
		database = "zitadel"
	}
	call := strings.Join(args, " ")
	if strings.Contains(call, " psql ") {
		if len(payload) != 0 {
			t.Fatal("archive reached a database query")
		}
		if strings.Contains(call, "GRANT ") {
			if database != "portal" || args[len(args)-1] != "--command="+pairedPortalRuntimeConnectSQL || !reflect.DeepEqual(*writes, []string{"portal"}) {
				t.Fatalf("unexpected grant: %q after %v", args, *writes)
			}
			*writes = append(*writes, "portal connect")
			if fault == "runtime role cannot connect" {
				return []byte("f\n"), nil
			}
			if fault == "runtime grant fails" {
				return []byte("t\n"), errors.New("exit status 1")
			}
			return []byte("t\n"), nil
		}
		if fault == "nonempty identity database" && database == "zitadel" {
			return []byte("f\n"), nil
		}
		if database == "portal" && !strings.Contains(call, pairedPortalRuntimeRoleSQL) {
			t.Fatal("portal preflight did not check the runtime role")
		}
		if fault == "missing runtime role" && database == "portal" {
			return []byte("f\n"), nil
		}
		return []byte("t\n"), nil
	}
	if !strings.Contains(call, " pg_restore ") || !strings.Contains(call, "--single-transaction") ||
		!strings.Contains(call, "--exit-on-error") || !strings.Contains(call, "--dbname="+database) || !reflect.DeepEqual(payload, data[database]) {
		t.Fatalf("unsafe restore arguments: %q", args)
	}
	*writes = append(*writes, database)
	if fault == "binding changed after first import" {
		f.resources[identityServiceKey]["metadata"].(object)["resourceVersion"] = "17"
	}
	return nil, nil
}
