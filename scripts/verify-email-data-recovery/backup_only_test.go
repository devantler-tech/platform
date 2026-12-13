package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

type mailboxBackupAPI struct {
	sourceAPI
	created []object
}

func (a *mailboxBackupAPI) call(ctx context.Context, input []byte, args ...string) ([]byte, error) {
	if args[0] == "get" {
		return a.sourceAPI.call(ctx, nil, args...)
	}
	if args[0] != "create" {
		return nil, errors.New("unexpected command")
	}
	var manifest object
	if err := json.Unmarshal(input, &manifest); err != nil {
		return nil, err
	}
	a.created = append(a.created, manifest)
	if text(manifest, "kind") != "Backup" {
		return nil, errors.New("unexpected resource")
	}
	child(manifest, "metadata")["uid"] = "owned-backup-uid"
	completedAt := time.Now().UTC().Format(time.RFC3339)
	manifest["status"] = object{"phase": "Completed", "completionTimestamp": completedAt}
	// The receipt belongs to this backup. Complete it after the driver has
	// captured its freshness cutoff, even if preflight crossed a second.
	for _, receipt := range items(a.objects["list podvolumebackups.velero.io"], "items") {
		child(receipt, "status")["completionTimestamp"] = completedAt
	}
	a.objects["backups.velero.io"] = manifest
	return json.Marshal(manifest)
}

func TestMailboxBackupOnlyUsesLiveVolumeWithoutMailboxCredential(t *testing.T) {
	t.Chdir("../..")
	for _, test := range []struct {
		name, verdict       string
		wrongClaim, overlap bool
		exitCode, writes    int
	}{
		{name: "serving volume", verdict: "EMAIL_DATA_BACKUP=PASS source=RETAINED data=CAPTURED backup=RETAINED_24H", writes: 1},
		{name: "foreign receipt", verdict: "EMAIL_DATA_BACKUP=UNVERIFIED stage=backup cleanup=RETAINED", wrongClaim: true, exitCode: 2, writes: 1},
		{name: "mailbox backup already active", verdict: "EMAIL_DATA_BACKUP=UNVERIFIED stage=backup-in-progress cleanup=NOT_STARTED", overlap: true, exitCode: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			pod, claim, pv := declaredServing(t)
			mailVolume := items(child(pod, "spec"), "volumes")[0]
			_, receipt, _, _ := backupProofFixture()
			child(child(receipt, "spec"), "pod")["uid"] = text(child(pod, "metadata"), "uid")
			child(receipt, "spec")["volume"] = text(mailVolume, "name")
			child(child(receipt, "metadata"), "labels")["velero.io/pvc-uid"] = text(child(claim, "metadata"), "uid")
			if test.wrongClaim {
				child(child(receipt, "metadata"), "labels")["velero.io/pvc-uid"] = "another-claim"
			}
			api := &mailboxBackupAPI{sourceAPI: sourceAPI{objects: map[string]object{
				"Pod": pod, "PersistentVolumeClaim": claim, "PersistentVolume": pv,
				"Deployment":                       object{"metadata": object{"name": "velero"}, "spec": object{"template": object{"spec": object{"containers": []any{object{"name": "velero", "image": "velero/velero:v1.18.4"}}}}}},
				"backupstoragelocations.velero.io": object{"metadata": object{"name": "default"}, "status": object{"phase": "Available"}},
				"backuprepositories.velero.io": object{"metadata": object{"name": "private-mail-default-kopia"}, "spec": object{
					"volumeNamespace": "private-mail", "backupStorageLocation": "default", "repositoryType": "kopia",
				}, "status": object{"phase": "Ready"}},
				"ConfigMap":                       object{"metadata": object{"name": recoveryBackupVolumePolicy}, "data": object{"policy.yaml": "version: v1"}},
				"list backups.velero.io":          object{"items": []any{}},
				"list schedules.velero.io":        object{"items": []any{object{"spec": object{"paused": true}}}},
				"list podvolumebackups.velero.io": object{"items": []any{receipt}},
			}}}
			if test.overlap {
				api.objects["list backups.velero.io"] = object{"items": []any{object{
					"spec":   object{"includedNamespaces": []any{"private-mail"}},
					"status": object{"phase": "InProgress"},
				}}}
			}
			env := confirmedInvocation()
			env["EMAIL_DATA_RECOVERY_CONFIRM"] = "verify-email-data-backup"
			var output bytes.Buffer
			exitCode := runRecovery(t.Context(), func(key string) string { return env[key] }, api, &output)
			if exitCode != test.exitCode || output.String() != test.verdict+"\n" {
				t.Fatalf("exit %d, receipt %q", exitCode, output.String())
			}
			if len(api.created) != test.writes || (test.writes == 1 && text(api.created[0], "kind") != "Backup") {
				t.Fatalf("unexpected backup-only writes: %v", api.created)
			}
		})
	}
}
