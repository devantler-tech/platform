package main

import "testing"

func TestClickHouseSourceFootprintMustDescribeOneMount(t *testing.T) {
	const gib = 1 << 30
	if used, err := parseCorootClickHouseUsedBytes("      Used\n" + "1073741824\n"); err != nil || used != gib {
		t.Fatalf("the expected bounded GNU df response was refused: bytes=%d error=%v", used, err)
	}
	for _, invalid := range []string{"", "Used\n0", "Used\n-1", "Used\n37580963841", "Used\n45\n49", "Size\n49"} {
		if used, err := parseCorootClickHouseUsedBytes(invalid); err == nil || used != 0 {
			t.Fatalf("an empty, unbounded or ambiguous read was accepted: %q", invalid)
		}
	}
}

func TestClickHouseBudgetProtectsTheExactServingPair(t *testing.T) {
	sources := clickHousePlanFixture()
	selector := object{
		"app.kubernetes.io/component":  "clickhouse",
		"app.kubernetes.io/managed-by": "coroot-operator",
		"app.kubernetes.io/part-of":    "coroot",
	}
	budget := object{
		"apiVersion": "policy/v1", "kind": "PodDisruptionBudget",
		"metadata": object{
			"name": corootClickHouseBudgetName, "namespace": corootClickHouseNamespace,
			"uid": "88888888-8888-4888-8888-888888888888", "resourceVersion": "1", "generation": float64(1),
		},
		"spec": object{"maxUnavailable": float64(1), "selector": object{"matchLabels": selector}},
		"status": object{
			"expectedPods": float64(2), "currentHealthy": float64(2), "desiredHealthy": float64(1),
			"disruptionsAllowed": float64(1), "observedGeneration": float64(1),
			"conditions": []any{object{"type": "DisruptionAllowed", "status": "True"}},
		},
	}
	pods := []object{}
	for _, source := range sources.Members {
		pods = append(pods, object{
			"apiVersion": "v1", "kind": "Pod",
			"metadata": object{
				"name": source.Pod.Name, "namespace": source.Pod.Namespace, "uid": source.Pod.UID,
				"resourceVersion": "1", "labels": selector,
			},
			"status": object{"phase": "Running", "conditions": []any{object{"type": "Ready", "status": "True"}}},
		})
	}
	if !corootClickHouseBudgetProtectsMembers(budget, pods, sources) {
		t.Fatal("the current PDB with one available disruption must protect both members")
	}
	if corootClickHouseBudgetProtectsMembers(budget, append(pods, pods[0]), sources) ||
		corootClickHouseBudgetProtectsMembers(budget, pods[:1], sources) {
		t.Fatal("an incomplete or ambiguous current selector result must stop staging")
	}
	status := valueObject(budget, "status")
	status["disruptedPods"] = object{sources.Members[1].Pod.Name: "2026-12-02T22:00:00Z"}
	if corootClickHouseBudgetProtectsMembers(budget, pods, sources) {
		t.Fatal("an active disruption must stop staging")
	}
	delete(status, "disruptedPods")
	status["observedGeneration"] = float64(0)
	if corootClickHouseBudgetProtectsMembers(budget, pods, sources) {
		t.Fatal("an outdated budget status must stop staging")
	}
}
