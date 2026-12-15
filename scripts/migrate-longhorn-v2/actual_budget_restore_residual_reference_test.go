package main

import "testing"

func TestActualBudgetDetachedResidueRejectsAlternateClaimReferences(t *testing.T) {
	const namespace = "actual-budget-recovery-46348293678"
	const targetPV = "pvc-40000000-0000-0000-0000-000000000001"
	exact := benchmarkResource{Namespace: namespace, Name: "actual-budget-actualbudget-data", UID: "40000000-0000-0000-0000-000000000001"}
	makeClaim := func(identity benchmarkResource, pv string) object {
		return object{"apiVersion": "v1", "kind": "PersistentVolumeClaim",
			"metadata": object{"name": identity.Name, "namespace": identity.Namespace, "uid": identity.UID, "resourceVersion": "18"},
			"spec":     object{"volumeName": pv}}
	}
	other := benchmarkResource{Namespace: "workload", Name: "different", UID: "40000000-0000-0000-0000-000000000002"}
	companion := other
	companion.Namespace = namespace
	duplicateID := other
	duplicateID.UID = exact.UID
	for _, trial := range []struct {
		name    string
		claims  []object
		allowed bool
	}{
		{"original and unrelated claim", []object{makeClaim(exact, targetPV), makeClaim(other, "unrelated")}, true},
		{"foreign prebind", []object{makeClaim(exact, targetPV), makeClaim(other, targetPV)}, false},
		{"extra claim in the isolated namespace", []object{makeClaim(exact, targetPV), makeClaim(companion, "unrelated")}, false},
		{"duplicate identity outside the namespace", []object{makeClaim(exact, targetPV), makeClaim(duplicateID, "unrelated")}, false},
		{"original missing", []object{makeClaim(other, "unrelated")}, false},
		{"original references another PV", []object{makeClaim(exact, "unrelated")}, false},
	} {
		t.Run(trial.name, func(t *testing.T) {
			if result := hasOnlyActualBudgetResidualClaim(trial.claims, exact, targetPV); result != trial.allowed {
				t.Fatalf("complete claim scope verdict = %v, want %v", result, trial.allowed)
			}
		})
	}
}

func TestActualBudgetDetachedResidueRecognizesAlternateRestoreScopes(t *testing.T) {
	const namespace = "actual-budget-recovery-46348293678"
	for _, trial := range []struct {
		name, restore string
		spec          object
		intersects    bool
	}{
		{"original Restore", namespace, nil, true},
		{"another Restore maps into the namespace", "retry", object{"namespaceMapping": object{"actual-budget": namespace}}, true},
		{"another Restore includes the namespace directly", "retry", object{"includedNamespaces": []any{"other", namespace}}, true},
		{"unrelated Restore", "other", object{"namespaceMapping": object{"sample": "other"}}, false},
	} {
		t.Run(trial.name, func(t *testing.T) {
			restore := object{"metadata": object{"name": trial.restore}, "spec": trial.spec}
			if got := actualBudgetResidualRestoreTargetsNamespace(restore, namespace); got != trial.intersects {
				t.Fatalf("namespace intersection = %v, want %v", got, trial.intersects)
			}
		})
	}
}
