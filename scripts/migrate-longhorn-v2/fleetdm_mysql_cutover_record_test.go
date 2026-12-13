package main

import (
	"strings"
	"testing"
)

func TestFleetDMCutoverCheckpointKeepsTheOriginalAndStageAcrossRecovery(t *testing.T) {
	stage, original := fleetDMStageCutoverFixture()
	original.StartedAt = "2026-12-03T20:00:00Z"
	record := fleetDMCutoverRecord{
		Run: "7100002", Source: strings.Repeat("a", 40), AttemptRun: "7100002", AttemptSource: strings.Repeat("a", 40),
		Phase: "qualified", Witness: fleetDMMySQLCutoverSource{Original: original, Stage: stage, MySQLIdentity: strings.Repeat("c", 64),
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
	hold := paused
	hold.Phase = "pod-hold-requested"
	stop := hold
	stop.Phase, stop.ShutdownRequested = "stop-requested", "2026-12-03T21:00:00Z"
	if !paused.accepts(hold) || !hold.accepts(stop) || paused.accepts(stop) {
		t.Fatal("the stop request did not require a separate Pod hold")
	}
	badTime := stop
	badTime.ShutdownRequested = "2026-12-03T19:00:00Z"
	if hold.accepts(badTime) {
		t.Fatal("an old stop timestamp was accepted for the current process")
	}
	verified := stop
	verified.Phase, verified.ShutdownVerified = "stop-verified", "2026-12-03T21:00:02Z"
	if !stop.accepts(verified) || hold.accepts(verified) {
		t.Fatal("the shutdown proof was accepted without the exact request")
	}
	copying := verified
	copying.Phase, copying.Copy.Executor = "copy-requested", "exact-workflow-user"
	pending := copying
	pending.Copy.Pending = "policy"
	policy := pending
	policy.Copy.Policy = benchmarkResource{Name: "lh-fleetdm-copy-" + copying.Run, UID: "10000000-0000-0000-0000-000000000022"}
	policy.Copy.Pending = ""
	if !verified.accepts(copying) || !copying.accepts(pending) || !pending.accepts(policy) || copying.accepts(policy) {
		t.Fatal("a copy asset was accepted without a durable request for its exact identity")
	}
	outOfOrder := policy
	outOfOrder.Copy.Pending = "pod"
	if policy.accepts(outOfOrder) {
		t.Fatal("the copy Pod was admitted before isolation and gate assets were verified")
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
