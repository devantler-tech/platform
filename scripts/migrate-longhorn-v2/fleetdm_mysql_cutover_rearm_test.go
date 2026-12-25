package main

import (
	"context"
	"encoding/json"
	"errors"

	"strings"
	"testing"
)

func TestFleetDMRearmRequiresTheSameRestoredOriginalAndUntouchedStage(t *testing.T) {
	stage, original := fleetDMStageCutoverFixture()
	original.Generation = 11
	original.Revision = "original-revision"
	original.Container = "containerd://" + strings.Repeat("a", 64)
	original.StartedAt = "2026-12-03T20:00:00Z"
	original.Volume.ClaimVersion, original.Volume.PVVersion = "1", "2"
	witness := fleetDMMySQLCutoverSource{Original: original, Stage: stage, MySQLIdentity: strings.Repeat("b", 64),
		Journal: benchmarkResource{Name: fleetDMStageRecordName, Namespace: fleetDMCutoverJournalNamespace,
			UID: "10000000-0000-0000-0000-000000000022"}}
	prior := fleetDMCutoverRecord{Run: "7100002", Source: strings.Repeat("c", 40), AttemptRun: "7100003",
		AttemptSource: strings.Repeat("d", 40), Phase: "stop-requested", Recovery: fleetDMOriginalRecoveryComplete,
		Witness: witness, ShutdownRequested: "2026-12-03T21:00:00Z"}
	restored := witness
	restored.Original.Pod.UID = "10000000-0000-0000-0000-000000000023"
	restored.Original.Container = "containerd://" + strings.Repeat("b", 64)
	restored.Original.StartedAt = "2026-12-03T21:00:09Z"
	restored.Original.Generation += 2
	restored.Original.Volume.ClaimVersion, restored.Original.Volume.PVVersion = "3", "4"
	interruptedCopy := prior
	interruptedCopy.Phase = "copy-requested"
	interruptedCopy.ShutdownVerified = "2026-12-03T21:00:02Z"
	interruptedCopy.Copy = fleetDMCopyCheckpoint{
		Executor: "system:admin",
		Policy:   benchmarkResource{Name: "lh-fleetdm-copy-" + prior.Run, UID: "10000000-0000-0000-0000-000000000030"},
		Binding:  benchmarkResource{Name: "lh-fleetdm-copy-" + prior.Run, UID: "10000000-0000-0000-0000-000000000031"},
		Isolation: benchmarkResource{Name: fleetDMCopyIsolation.Prefix + prior.Run, Namespace: fleetDMNamespace,
			UID: "10000000-0000-0000-0000-000000000032"},
		Gate: benchmarkResource{Name: fleetDMCopyGate + prior.Run, Namespace: fleetDMNamespace,
			UID: "10000000-0000-0000-0000-000000000033"},
	}
	if !interruptedCopy.valid() || interruptedCopy.Copy.nextAsset() != "pod" {
		t.Fatal("the recovered copy fixture does not match the pre-Pod journal")
	}
	if !fleetDMRearmEvidenceMatches(interruptedCopy, restored) {
		t.Error("rearm rejected the same original after recovering a copy that created no Pod")
	}
	interruptedCopy.Copy.Pod = benchmarkResource{Name: fleetDMCopyPodStem + prior.Run, Namespace: fleetDMNamespace,
		UID: "10000000-0000-0000-0000-000000000034"}
	if !interruptedCopy.valid() || fleetDMRearmEvidenceMatches(interruptedCopy, restored) {
		t.Error("a prior copy Pod must prevent an automatic rearm")
	}
	released := interruptedCopy
	released.Phase = "copy-release-requested"
	if !released.valid() || !fleetDMRearmEvidenceMatches(released, restored) {
		t.Error("rearm rejected the restored original after an interrupted copy release")
	}
	released.Phase = "copy-verified"
	if !released.valid() || fleetDMRearmEvidenceMatches(released, restored) {
		t.Error("an already verified copy must prevent a fresh cutover")
	}
	moved := restored
	moved.Original.Node = "prod-worker-2"
	if !fleetDMRearmEvidenceMatches(prior, moved) {
		t.Fatal("the same source volume could not be recognized after recovery on another worker")
	}
	moved.RestoredObservation = strings.Repeat("f", 64)
	if moved.matchesStagedVolume() {
		t.Fatal("a moved writer was allowed to reuse the stage without current copy placement")
	}
	moved.QualifiedCopyNode = benchmarkResource{Name: stage.Node, UID: "10000000-0000-0000-0000-000000000026"}
	if !moved.matchesStagedVolume() {
		t.Fatal("the historical stage and qualified copy placement could not be bound together")
	}
	moved.RestoredObservation = ""
	if moved.matchesStagedVolume() {
		t.Fatal("the journal accepted a requalified copy node without a fresh restored source observation")
	}
	for _, test := range []struct {
		name  string
		drift func(*fleetDMCutoverRecord, *fleetDMMySQLCutoverSource)
	}{
		{name: "same restored original"},
		{name: "previous recovery incomplete", drift: func(r *fleetDMCutoverRecord, _ *fleetDMMySQLCutoverSource) {
			r.Recovery = fleetDMOriginalRecoveryRequested
		}},
		{name: "old work may have copied data", drift: func(r *fleetDMCutoverRecord, _ *fleetDMMySQLCutoverSource) {
			r.Copy.Pending = "pod"
		}},
		{name: "retained original was replaced", drift: func(_ *fleetDMCutoverRecord, w *fleetDMMySQLCutoverSource) {
			w.Original.Volume.ClaimUID = "10000000-0000-0000-0000-000000000024"
		}},
		{name: "ready epoch does not belong to the restoration", drift: func(r *fleetDMCutoverRecord, w *fleetDMMySQLCutoverSource) {
			w.Original.StartedAt = r.Witness.Original.StartedAt
		}},
		{name: "database identity changed", drift: func(_ *fleetDMCutoverRecord, w *fleetDMMySQLCutoverSource) {
			w.MySQLIdentity = strings.Repeat("e", 64)
		}},
		{name: "target stage changed", drift: func(_ *fleetDMCutoverRecord, w *fleetDMMySQLCutoverSource) {
			w.Stage.Probe.UID = "10000000-0000-0000-0000-000000000025"
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			before, observed := prior, restored
			if test.drift != nil {
				test.drift(&before, &observed)
			}
			if fleetDMRearmEvidenceMatches(before, observed) != (test.drift == nil) {
				t.Fatal("unexpected evidence match for a new migration attempt")
			}
		})
	}
}

func TestFleetDMRecoveryArchiveIsImmutableAndSafeToRetry(t *testing.T) {
	previous, _ := fleetDMPendingRecoveryFixture(t, "copy-requested", "policy")
	previous.Phase, previous.Recovery, previous.ShutdownVerified = "stop-requested", fleetDMOriginalRecoveryComplete, ""
	previous.Copy = fleetDMCopyCheckpoint{}
	journal, err := previous.object()
	if err != nil {
		t.Fatal(err)
	}
	journalUID := "10000000-0000-0000-0000-000000000022"
	valueObject(journal, "metadata")["uid"] = journalUID
	currentSource := strings.Repeat("a", 40)
	sourceResponse := []byte(currentSource + "\trefs/heads/main\n")
	var archived object
	var creates int
	c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
		if program == "git" {
			return sourceResponse, nil
		}
		if program != "kubectl" || len(args) < 3 {
			t.Fatalf("unexpected command: %s %v", program, args)
		}
		switch args[2] {
		case "get":
			if archived == nil {
				return nil, nil
			}
			return json.Marshal(archived)
		case "create":
			creates++
			if json.Unmarshal(data, &archived) != nil || value(archived, "immutable") != true ||
				text(archived, "metadata", "annotations", fleetDMArchivedJournalUID) != journalUID ||
				text(archived, "data", "record") != text(journal, "data", "record") {
				t.Fatal("the previous recovery was not preserved as an immutable exact copy")
			}
			meta := valueObject(archived, "metadata")
			meta["uid"], meta["resourceVersion"] = "10000000-0000-0000-0000-000000000023", "4"
			return nil, errors.New("create response was lost")
		default:
			t.Fatalf("unexpected request: %v", args)
			return nil, nil
		}
	}}
	for range 2 {
		if err := c.archiveFleetDMRecoveryJournal(t.Context(), journal, previous, currentSource); err != nil {
			t.Fatal(err)
		}
	}
	valueObject(archived, "metadata", "annotations")[fleetDMArchivedJournalUID] = "foreign"
	if err := c.archiveFleetDMRecoveryJournal(t.Context(), journal, previous, currentSource); err == nil || creates != 1 {
		t.Fatalf("an existing conflicting archive was accepted or recreated: %v, creates=%d", err, creates)
	}
}
