package main

import (
	"strings"
	"testing"
)

func TestCNPGProofRetirementRequiresEachDestructiveCheckpoint(t *testing.T) {
	record := recoveredArchiveReceiptFixture(t)
	record.Phase = cnpgArchiveCredentialRetired
	scope := cnpgProofRetirementScope{record: record, digest: strings.Repeat("a", 64)}
	fences := map[string]benchmarkFenceReceipt{
		"lh-cnpg-proof-reclaim-pv-" + record.Run: {
			PolicyUID: "11111111-2222-4333-8444-555555555555", BindingUID: "11111111-2222-4333-8444-555555555556",
		},
		"lh-cnpg-proof-reclaim-pvc-" + record.Run: {
			PolicyUID: "11111111-2222-4333-8444-555555555557", BindingUID: "11111111-2222-4333-8444-555555555558",
		},
	}
	start := cnpgProofRetirementProgress{Run: "9841", Source: strings.Repeat("b", 40), Digest: scope.digest, Phase: cnpgProofHibernationRequested, Fences: fences}
	bound := start
	bound.Phase, bound.Fences = cnpgProofFencesBound, fences
	ready := bound
	ready.Phase = cnpgProofReclaimRequested
	remove := ready
	remove.Phase = cnpgProofStorageRemovalRequested
	reclaimed := remove
	reclaimed.Phase = cnpgProofStorageRemoved
	done := reclaimed
	done.Phase = cnpgProofRetirementComplete
	sequence := []cnpgProofRetirementProgress{start, bound, ready, remove, reclaimed, done}
	for i, progress := range sequence {
		if !validCNPGProofRetirementProgress(scope, progress) {
			t.Fatalf("rejected valid phase %s", progress.Phase)
		}
		for j, next := range sequence {
			if (j == i+1) != canAdvanceCNPGProofRetirement(scope, progress, next) {
				t.Fatalf("unexpected transition result from %s to %s", progress.Phase, next.Phase)
			}
		}
	}
	withoutFence := bound
	withoutFence.Fences = map[string]benchmarkFenceReceipt{}
	if canAdvanceCNPGProofRetirement(scope, start, withoutFence) {
		t.Fatal("allowed reclaim without both admission fences")
	}
	wrongProof := ready
	wrongProof.Digest = strings.Repeat("c", 64)
	if canAdvanceCNPGProofRetirement(scope, bound, wrongProof) {
		t.Fatal("allowed the retirement journal to switch proofs")
	}
	changedSource := ready
	changedSource.Source = strings.Repeat("c", 40)
	if canAdvanceCNPGProofRetirement(scope, bound, changedSource) {
		t.Fatal("changed the execution source within a phase transition")
	}
	pending := start
	pending.Fences = nil
	pending.FencePending = "policy/lh-cnpg-proof-reclaim-pv-" + record.Run
	if !validCNPGProofRetirementProgress(scope, pending) || canAdvanceCNPGProofRetirement(scope, pending, bound) {
		t.Fatal("an unresolved policy create cleared the reclaim fence gate")
	}
}
