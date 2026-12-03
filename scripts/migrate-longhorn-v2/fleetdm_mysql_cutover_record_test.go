package main

import (
	"strings"
	"testing"
)

func TestFleetDMCutoverCheckpointKeepsTheOriginalAndStageAcrossRecovery(t *testing.T) {
	stage, original := fleetDMStageCutoverFixture()
	record := fleetDMCutoverRecord{
		Run: "7100002", Source: strings.Repeat("a", 40), AttemptRun: "7100002", AttemptSource: strings.Repeat("a", 40),
		Phase: "qualified", Witness: fleetDMMySQLCutoverSource{Original: original, Stage: stage,
			Journal: benchmarkResource{Name: fleetDMStageRecordName, Namespace: fleetDMCutoverJournalNamespace,
				UID: "10000000-0000-0000-0000-000000000010"}},
	}
	requested := record
	requested.Phase = "pause-requested"
	paused := requested
	paused.Phase = "paused"
	if !record.accepts(requested) || !requested.accepts(paused) || record.accepts(paused) || paused.accepts(record) {
		t.Fatal("cutover advanced without recording the exact pause request")
	}
	retry := requested
	retry.AttemptRun, retry.AttemptSource = "7100003", strings.Repeat("b", 40)
	if !requested.accepts(retry) || record.accepts(retry) {
		t.Fatal("an executor change did not preserve the current phase")
	}
	retry.Witness.Original.Pod.UID = "10000000-0000-0000-0000-000000000011"
	if requested.accepts(retry) {
		t.Fatal("a new executor took ownership of a different source")
	}
	rebound := paused
	rebound.Witness.Stage.Volume.UID = "10000000-0000-0000-0000-000000000012"
	if requested.accepts(rebound) {
		t.Fatal("an advanced phase accepted a different destination")
	}
	cm, err := paused.object()
	if err != nil {
		t.Fatal(err)
	}
	valueObject(cm, "metadata")["uid"] = "10000000-0000-0000-0000-000000000013"
	valueObject(cm, "metadata")["resourceVersion"] = "15"
	if seen, err := readFleetDMCutoverRecord(cm); err != nil || seen != paused {
		t.Fatalf("the exact checkpoint did not survive native readback: %v", err)
	}
	valueObject(cm, "metadata", "annotations")[fleetDMPauseOwner] = "foreign"
	if _, err := readFleetDMCutoverRecord(cm); err == nil {
		t.Fatal("a foreign hold was accepted as an owned cutover")
	}
}
