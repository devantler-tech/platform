package main

import (
	"testing"
	"time"
)

func TestCNPGProofRetirementRequiresAnUnexpiredRecoveryWindow(t *testing.T) {
	now := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	for _, trial := range []struct {
		policy, stopped string
		valid           bool
	}{
		{"30d", "2026-11-28T00:46:52Z", true},
		{"30d", "2026-11-01T23:59:59Z", false},
		{"21d", "2026-11-28T00:46:52Z", true},
		{"21d", "2026-11-13T23:59:59Z", false},
		{"30d", "2026-12-05T00:00:01Z", false},
		{"30d", "", false},
		{"1d", "2026-11-28T00:46:52Z", false},
		{"", "2026-11-28T00:46:52Z", false},
	} {
		store := object{"spec": object{"retentionPolicy": trial.policy}}
		backup := object{"status": object{"stoppedAt": trial.stopped}}
		if got := cnpgProofBackupStillRetained(store, backup, now); got != trial.valid {
			t.Errorf("retention=%q stopped=%q admitted=%t, want %t", trial.policy, trial.stopped, got, trial.valid)
		}
	}
}

func TestCNPGProofRetirementRequiresTheExactServingDatabaseAndArchive(t *testing.T) {
	record := recoveredArchiveReceiptFixture(t)
	record.Phase = cnpgArchiveCredentialRetired
	tests := map[string]func(*cnpgProofRecord, object, object, object){
		"settled V2 source with changed replica roster": nil,
		"proof is still using its archive credential": func(r *cnpgProofRecord, _, _, _ object) {
			r.Phase = "restore-verified"
		},
		"proof has no recovery receipt": func(r *cnpgProofRecord, _, _, _ object) {
			r.RestoreReceipt = nil
		},
		"proof already retired": func(r *cnpgProofRecord, _, _, _ object) {
			r.Cleaned = true
		},
		"source primary replacement in progress": func(_ *cnpgProofRecord, c, _, _ object) {
			valueObject(c, "status")["targetPrimary"] = "umami-db-2"
		},
		"source still declares V1": func(_ *cnpgProofRecord, c, _, _ object) {
			valueObject(c, "spec", "storage")["storageClass"] = "longhorn-wffc"
		},
		"source is a replacement cluster": func(_ *cnpgProofRecord, c, _, _ object) {
			valueObject(c, "metadata")["uid"] = "98765432-1111-4111-8111-111111111111"
		},
		"source is missing a replica": func(_ *cnpgProofRecord, c, _, _ object) {
			valueObject(c, "status")["readyInstances"] = float64(3)
		},
		"backup belongs to another cluster": func(_ *cnpgProofRecord, _, _, b object) {
			valueObject(b, "status", "pluginMetadata")["clusterUID"] = "98765432-1111-4111-8111-111111111111"
		},
		"backup identity has changed": func(_ *cnpgProofRecord, _, _, b object) {
			valueObject(b, "status")["backupId"] = "20261101T230000"
		},
		"archive points elsewhere": func(_ *cnpgProofRecord, _, s, _ object) {
			valueObject(s, "spec", "configuration")["destinationPath"] = "s3://unexpected/cnpg/umami-db"
		},
	}
	for name, drift := range tests {
		t.Run(name, func(t *testing.T) {
			r := record
			c, s, b := recoverySourceFixture(r.Target)
			c["apiVersion"], c["kind"] = "postgresql.cnpg.io/v1", "Cluster"
			valueObject(c, "metadata")["uid"] = "12345678-1000-4000-8000-000000000001"
			valueObject(s, "metadata")["uid"] = "12345678-1000-4000-8000-000000000002"
			r.Archive = archiveBindingFixture(c, s)
			r.Plan.Source.ClusterUID, r.Plan.Source.StoreUID = r.Archive.ClusterUID, r.Archive.StoreUID
			valueObject(c, "spec", "storage")["storageClass"] = "longhorn-v2"
			valueObject(c, "spec")["instances"] = float64(4)
			valueObject(c, "status")["readyInstances"] = float64(4)
			valueObject(c, "status")["currentPrimary"] = "umami-db-1"
			valueObject(c, "status")["targetPrimary"] = "umami-db-1"
			s["apiVersion"], s["kind"] = "barmancloud.cnpg.io/v1", "ObjectStore"
			b["apiVersion"], b["kind"] = "postgresql.cnpg.io/v1", "Backup"
			valueObject(b, "metadata")["name"] = r.Backup.Name
			valueObject(b, "metadata")["uid"] = r.Backup.UID
			valueObject(b, "metadata")["labels"] = object{"storage.platform.devantler.tech/recovery-run": r.Run, "app.kubernetes.io/managed-by": "github-actions"}
			valueObject(b, "status", "pluginMetadata")["clusterUID"] = r.Archive.ClusterUID
			valueObject(b, "status", "pluginMetadata")["timeline"] = r.Plan.Barrier.Timeline
			valueObject(b, "status")["backupId"] = r.Plan.Source.BackupID
			valueObject(b, "status")["beginLSN"] = "2/80"
			valueObject(b, "status")["endLSN"] = "2/FF"
			if drift != nil {
				drift(&r, c, s, b)
			}
			err := verifyCNPGProofRetirementArchive(r, c, s, b)
			if (err != nil) != (drift != nil) {
				t.Fatalf("unexpected archive retirement qualification: %v", err)
			}
		})
	}
}
