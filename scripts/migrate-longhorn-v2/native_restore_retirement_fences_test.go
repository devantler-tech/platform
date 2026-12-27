package main

import (
	"encoding/json"
	"testing"
)

func TestNativeRestoreReclaimProtectsBothKubernetesReferences(t *testing.T) {
	t.Parallel()
	record, seed, state := nativeRestoreStateFixture(t, "completed")
	policies, err := nativeRestoreReclaimFences(record, seed, state)
	if err != nil {
		t.Fatal(err)
	}
	if len(policies) != 2 {
		t.Fatal("the original PV and PVC both need reference policies")
	}
	fixture, err := json.Marshal(policies)
	if err != nil {
		t.Fatal(err)
	}
	binary := buildNativeRetirementProof(t)
	if output, err := runNativeRetirementProof(t, binary, "LONGHORN_RESTORE_RECLAIM_FENCE_FIXTURE="+string(fixture), "TestNativeRestoreReclaimReferenceDecisions"); err != nil {
		t.Fatalf("native reference admission proof failed: %v\n%s", err, output)
	}
}
