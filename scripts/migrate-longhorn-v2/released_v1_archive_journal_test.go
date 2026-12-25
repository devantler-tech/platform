package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestReleasedV1DatabaseArchiveBindsOnlyTheReviewedHistoricalSources(t *testing.T) {
	for _, target := range []struct {
		namespace, claim, capacity string
		gib                        int64
		legacy, database           bool
	}{
		{"wedding-app", "wedding-db-1", "2Gi", 2, true, false},
		{"wedding-app", "wedding-db-2", "2Gi", 2, false, true},
		{"wedding-app", "wedding-db-3", "2Gi", 2, false, true},
		{"observability", "coroot-db-1", "10Gi", 10, false, true},
		{"observability", "coroot-db-2", "10Gi", 10, false, true},
		{"observability", "coroot-db-8", "10Gi", 10, false, true},
		{"umami", "umami-db-1", "5Gi", 5, false, true},
		{"business-site-dev", "portal-preview-db-1", "2Gi", 2, false, true},
		{"wedding-app", "wedding-db-4", "2Gi", 2, false, false},
		{"business-site", "portal-preview-db-1", "2Gi", 2, false, false},
		{"observability", "coroot-db-8", "20Gi", 20, false, false},
	} {
		t.Run(target.namespace+"/"+target.claim, func(t *testing.T) {
			source := releasedV1Archive{
				PVName: detachedFixturePV, PVUID: "a3ac48df-928c-433b-ba6d-71e76406bc3a",
				VolumeUID: "c6347d4d-1c46-479f-acc9-004eaef89b36", TicketUID: "ba364e86-c2f0-4bdf-a958-97ce6e7c3d1c",
				Class: "longhorn-wffc", Capacity: target.capacity, Bytes: target.gib << 30,
				OriginalRef: object{"namespace": target.namespace, "name": target.claim, "uid": detachedFixtureClaimUID,
					"apiVersion": "v1", "kind": "PersistentVolumeClaim"},
			}
			record := releasedV1ArchiveRecord{Run: "123", Source: strings.Repeat("a", 40), Node: "prod-worker-1",
				AttemptRun: "123", AttemptSource: strings.Repeat("a", 40), Phase: "namespace-requested",
				Confirmation: strings.Repeat("b", 64), SourceVolume: source}
			legacy := releasedV1ArchiveInput{PV: source.PVName, Digest: record.Confirmation, Node: record.Node}
			database := legacy
			database.Database = true
			if record.valid() != (target.legacy || target.database) || record.matchesInput(legacy) != target.legacy ||
				record.matchesInput(database) != target.database {
				t.Fatal("archive scope and original identity do not match")
			}
		})
	}
}

func TestReleasedV1ArchiveJournalPersistsTheOriginalBeforeBinding(t *testing.T) {
	record := releasedV1ArchiveRecord{
		Run: "123", Source: strings.Repeat("a", 40), Node: "prod-worker-1", Phase: "namespace-requested",
		AttemptRun: "123", AttemptSource: strings.Repeat("a", 40),
		Confirmation: strings.Repeat("b", 64),
		SourceVolume: releasedV1Archive{
			PVName: detachedFixturePV, PVUID: "a3ac48df-928c-433b-ba6d-71e76406bc3a",
			VolumeUID: "c6347d4d-1c46-479f-acc9-004eaef89b36", TicketUID: "ba364e86-c2f0-4bdf-a958-97ce6e7c3d1c",
			Class: "longhorn-wffc", Capacity: "2Gi", Bytes: 2 << 30,
			OriginalRef: object{"namespace": "wedding-app", "name": "wedding-db-1", "uid": detachedFixtureClaimUID,
				"apiVersion": "v1", "kind": "PersistentVolumeClaim", "resourceVersion": "7"},
		},
	}
	if !record.valid() {
		t.Fatal("refused the complete initial archive record")
	}
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	var restored releasedV1ArchiveRecord
	if err := json.Unmarshal(raw, &restored); err != nil || !restored.valid() ||
		text(restored.SourceVolume.OriginalRef, "resourceVersion") != "7" {
		t.Fatal("the full original claimRef cannot be restored from the journal")
	}
	restored.Phase = "source-bind-requested"
	if restored.valid() {
		t.Fatal("source rebinding can begin with no recorded destination or replacement claim")
	}
	restored = record
	restored.SourceVolume.PVName = "pvc-" + archiveFixtureClaimUID
	if restored.valid() {
		t.Fatal("an unrelated PV can replace the recorded original")
	}
}
