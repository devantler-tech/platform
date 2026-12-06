package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestCNPGProofStorageReclaimFencesDoNotFenceTheSharedClass(t *testing.T) {
	record := recoveredArchiveReceiptFixture(t)
	record.Phase = cnpgArchiveCredentialRetired
	policies, err := cnpgProofRetirementFences(record)
	if err != nil || len(policies) != 2 {
		t.Fatalf("the exact recovery claim and PV need reference fences: %v", err)
	}
	for _, policy := range policies {
		matches, _ := value(policy, "spec", "matchConditions").([]any)
		if len(matches) != 1 {
			t.Fatal("expected one explicit match rule for the target binding")
		}
		match, ok := matches[0].(object)
		if !ok {
			t.Fatal("expected a structured match condition")
		}
		expression := text(match, "expression")
		if strings.Contains(expression, "longhorn-v2") ||
			!strings.Contains(expression, record.RestoreReceipt.PV.Name) ||
			!strings.Contains(expression, "oldObject") {
			t.Fatalf("the scoped fence could select other Longhorn V2 claims: %s", expression)
		}
	}
	record.RestoreReceipt = nil
	if _, err := cnpgProofRetirementFences(record); err == nil {
		t.Fatal("an unauthenticated receipt created retirement policies")
	}
}

func TestCNPGProofStorageUsesNativeReclaimAdmission(t *testing.T) {
	record := recoveredArchiveReceiptFixture(t)
	record.Phase = cnpgArchiveCredentialRetired
	policies, err := cnpgProofRetirementFences(record)
	if err != nil {
		t.Fatal(err)
	}
	fixture, err := json.Marshal(object{"policies": policies, "receipts": record.RestoreReceipt})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "test", "-mod=readonly", "-count=1", "-timeout=2m", "-run", "^TestCNPGProofReclaimReferenceDecisions$", ".")
	cmd.Dir = "testdata/retirement-fence-proof"
	cmd.Env = append(os.Environ(), "LONGHORN_CNPG_PROOF_RECLAIM_FIXTURE="+string(fixture))
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("CNPG recovery reference admission proof failed: %v\n%s", err, output)
	}
}
