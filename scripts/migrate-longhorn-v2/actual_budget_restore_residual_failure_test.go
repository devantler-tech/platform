package main

import "testing"

func TestActualBudgetResidualHistoryCannotTreatACompletedRestoreAsScratch(t *testing.T) {
	operation := "2026-11-30T03:47:01.0Z LONGHORN_V2_OPERATION: " + actualBudgetRestoreRetry + "\n"
	failure := "2026-11-30T04:13:48.0Z " + actualBudgetResidualFailureLine + "\n"
	if !actualBudgetResidualFailure([]byte(operation + failure)) {
		t.Fatal("the failed readback was refused")
	}
	for _, raw := range []string{
		failure,
		operation + "workflow cancelled",
		operation + failure + failure,
		operation + failure + "ACTUAL_BUDGET_V2_RESTORE=VERIFIED",
		operation + failure + "ACTUAL_BUDGET_RESTORED_CONTENT=VERIFIED",
	} {
		if actualBudgetResidualFailure([]byte(raw)) {
			t.Fatal("ambiguous or successful backup evidence was treated as failed scratch")
		}
	}
}
