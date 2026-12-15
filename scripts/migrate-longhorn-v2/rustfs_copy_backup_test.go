package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestRustFSBackupRanksOnlyQualifiedTransfersAndBindsTheLocation(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	original := benchmarkResource{Name: rustFSClaim, Namespace: rustFSNamespace, UID: rustFSFixtureUID(8)}
	location := rustFSObject("velero.io/v1", "BackupStorageLocation", "velero", "default", 44,
		object{"default": true, "accessMode": "ReadWrite", "provider": "aws",
			"objectStorage": object{"bucket": "fixture", "prefix": "velero"},
			"config":        object{"s3Url": "https://" + strings.Repeat("a", 32) + ".r2.cloudflarestorage.com"}},
		object{"phase": "Available", "lastValidationTime": now.Add(-time.Minute).Format(time.RFC3339)})
	valueObject(location, "metadata")["annotations"] = object{"meta.helm.sh/release-name": "velero", "meta.helm.sh/release-namespace": "velero"}
	repo := rustFSObject("velero.io/v1", "BackupRepository", "velero", "fixture-repo", 34,
		object{"volumeNamespace": rustFSNamespace, "backupStorageLocation": "default", "repositoryType": "kopia"}, object{"phase": "Ready"})
	valueObject(repo, "metadata")["labels"] = object{"velero.io/volume-namespace": rustFSNamespace, "velero.io/storage-location": "default", "velero.io/repository-type": "kopia"}

	parents := map[string]object{}
	transfer := func(name, parentPhase string, uid int, completed time.Time) object {
		parent := rustFSObject("velero.io/v1", "Backup", "velero", name, uid, object{"storageLocation": "default"},
			object{"phase": parentPhase, "startTimestamp": completed.Add(-time.Minute).Format(time.RFC3339),
				"completionTimestamp": completed.Add(time.Second).Format(time.RFC3339), "expiration": now.Add(72 * time.Hour).Format(time.RFC3339)})
		parents[name] = parent
		child := rustFSObject("velero.io/v1", "PodVolumeBackup", "velero", name+"-transfer", uid+1,
			object{"volume": "data", "backupStorageLocation": "default", "uploaderType": "kopia",
				"pod": object{"kind": "Pod", "namespace": rustFSNamespace, "name": "rustfs-fixture", "uid": rustFSFixtureUID(12)}},
			object{"phase": "Completed", "startTimestamp": completed.Add(-time.Second).Format(time.RFC3339),
				"completionTimestamp": completed.Format(time.RFC3339), "snapshotID": strings.Repeat("b", 64),
				"progress": object{"bytesDone": 4096, "totalBytes": 4096}})
		meta := valueObject(child, "metadata")
		meta["labels"] = object{"velero.io/pvc-uid": original.UID, "velero.io/backup-name": name, "velero.io/backup-uid": rustFSFixtureUID(uid)}
		meta["annotations"] = object{"velero.io/pvc-name": original.Name}
		meta["ownerReferences"] = []any{object{"apiVersion": "velero.io/v1", "kind": "Backup", "name": name, "uid": rustFSFixtureUID(uid), "controller": true}}
		return child
	}
	newest := transfer("new-backup", "InProgress", 20, now.Add(-time.Hour))
	ready := transfer("qualified-backup", "Completed", 25, now.Add(-2*time.Hour))
	c := client{context: "admin@prod", run: func(_ context.Context, payload []byte, program string, args ...string) ([]byte, error) {
		if payload != nil || program != "kubectl" || len(args) < 4 || args[2] != "get" {
			t.Fatalf("the backup selector attempted a write: %s %v", program, args)
		}
		switch args[3] {
		case "backupstoragelocations.velero.io":
			return json.Marshal(location)
		case "podvolumebackups.velero.io":
			return json.Marshal(object{"items": []any{newest, ready}})
		case "backuprepositories.velero.io":
			return json.Marshal(object{"items": []any{repo}})
		case "backups.velero.io":
			return json.Marshal(parents[args[4]])
		default:
			t.Fatalf("unexpected backup read: %s", args[3])
			return nil, nil
		}
	}}
	qualified, err := c.rustFSSelectBackup(t.Context(), original, rustFSBackupReceipt{}, now)
	if err != nil || qualified.Transfer != benchmarkIdentity(ready) || qualified.Location != benchmarkIdentity(location) ||
		!retentionDigest.MatchString(qualified.LocationSpec) {
		t.Fatalf("the newest qualified backup was not selected: %v", err)
	}
	valueObject(parents["new-backup"], "status")["phase"] = "Completed"
	pinned, err := c.rustFSSelectBackup(t.Context(), original, qualified, now)
	if err != nil || pinned != qualified {
		t.Fatalf("a recheck did not bind the recorded older receipt: %v", err)
	}
	valueObject(location, "status")["phase"] = "Unavailable"
	if _, err := c.rustFSSelectBackup(t.Context(), original, qualified, now); err == nil {
		t.Fatal("an unavailable backup location was accepted")
	}
	valueObject(location, "status")["phase"] = "Available"
	valueObject(location, "spec", "objectStorage")["prefix"] = "replacement"
	if _, err := c.rustFSSelectBackup(t.Context(), original, qualified, now); err == nil {
		t.Fatal("a moved backup destination was accepted using the old receipt")
	}
}
