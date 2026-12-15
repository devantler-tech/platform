package main

import (
	"encoding/json"
	"testing"
)

func TestOpenBaoAuditOriginalUsesTheServingMigrationJournal(t *testing.T) {
	for _, variant := range []string{"exact", "previous owner", "current destination moved", "original rebound"} {
		t.Run(variant, func(t *testing.T) {
			prior := openBaoStageRetirementFixture(t, "101", 100, false)
			serving := openBaoStageRetirementFixture(t, "202", 500, true)
			record := serving
			if variant == "previous owner" {
				record = prior
			}
			payload, err := json.Marshal(record)
			if err != nil {
				t.Fatal(err)
			}
			const uid = "a61fdcb3-a526-40d0-b41e-74054f13c042"
			member := serving.Plan.Input.Member
			journal := object{"apiVersion": "v1", "kind": "ConfigMap",
				"metadata": object{"name": openBaoPairJournalName(member), "namespace": openBaoPairJournalNamespace,
					"uid": uid, "resourceVersion": "2", "annotations": object{openBaoCopyFenceOwner: record.Plan.Run + ":" + record.Plan.Source}},
				"data": object{"record": string(payload)}}
			current := openBaoAuditSource{Claim: serving.Successors[1], PV: serving.Destinations[1].DestinationPV,
				Volume: serving.Destinations[1].DestinationVolume}
			if variant == "current destination moved" {
				current.PV = prior.Destinations[1].DestinationPV
			}
			if variant == "original rebound" {
				current.Claim = serving.Plan.Original.Disks[1].PVC
			}
			selected, err := bindOpenBaoAuditOriginal(journal, member, current)
			if (err == nil) != (variant == "exact") || err == nil && selected != serving.Plan.Original.Disks[1] {
				t.Fatalf("unexpected original audit source: %v", err)
			}
		})
	}
}
