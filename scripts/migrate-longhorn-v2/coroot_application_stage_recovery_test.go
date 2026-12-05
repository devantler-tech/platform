package main

import (
	"encoding/json"
	"testing"
)

func TestCorootApplicationStageRecoveryBindsExactJournalAndNewSource(t *testing.T) {
	const oldRun = "71234567890"
	const previousSource = "c60e4d96307e31ac98acb5c4efaee46df1bcacbf"
	const ns = corootApplicationNamespace
	before := corootApplicationSources{
		Controller: benchmarkResource{Name: corootApplication, Namespace: ns, UID: "a0000000-0000-0000-0000-000000000001"},
		Budget:     benchmarkResource{Name: corootApplication, Namespace: ns, UID: "a0000000-0000-0000-0000-000000000002"},
		Service:    benchmarkResource{Name: corootApplication, Namespace: ns, UID: "a0000000-0000-0000-0000-000000000003"},
		Members:    [2]corootApplicationMember{{Node: benchmarkResource{Name: "prod-worker-1"}}},
	}
	oldConfirmation, err := corootApplicationScope(before)
	if err != nil {
		t.Fatal(err)
	}
	stuck := corootApplicationStageRecord{
		Run: oldRun, Source: previousSource, AttemptRun: oldRun, AttemptSource: previousSource,
		Phase: "probe-started", Before: before, Confirmation: oldConfirmation,
		Claim: benchmarkResource{Name: corootApplicationStageClaimPrefix + oldRun, Namespace: ns, UID: "a0000000-0000-0000-0000-000000000004"},
		Pod:   benchmarkResource{Name: "coroot-app-stage-" + oldRun, Namespace: ns, UID: "a0000000-0000-0000-0000-000000000005"},
	}
	current := before
	current.Generation++
	raw, err := json.Marshal(stuck)
	if err != nil {
		t.Fatal(err)
	}
	cm := object{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": object{"name": stuck.name(), "namespace": "longhorn-system",
			"uid": "a0000000-0000-0000-0000-000000000006", "resourceVersion": "10",
			"annotations": object{corootApplicationCopyOwner: oldRun + ":" + previousSource}},
		"data": object{"record": string(raw)},
	}
	next, confirmation, err := corootApplicationProbeRecovery(cm, stuck, current)
	if err != nil || !retentionDigest.MatchString(confirmation) || next.Phase != "probe-create-requested" ||
		next.Claim != stuck.Claim || next.Run != stuck.Run || next.Source != stuck.Source ||
		next.Before != current || next.Pod != (benchmarkResource{}) || next.RecoveredFrom != confirmation {
		t.Fatal("the recovery must keep the original destination and bind its new source:", err)
	}
	if stuck.canAdvance(next) {
		t.Fatal("ordinary staging must not rebind the source")
	}
	if _, _, err := corootApplicationProbeRecovery(cm, stuck, before); err == nil {
		t.Fatal("ordinary same-lineage retries must use the normal operation")
	}
	current.Generation++
	if _, changed, err := corootApplicationProbeRecovery(cm, stuck, current); err != nil || changed == confirmation {
		t.Fatal("a newer serving source reused the old recovery confirmation")
	}
	valueObject(cm, "metadata")["uid"] = "a0000000-0000-0000-0000-000000000007"
	if _, changed, err := corootApplicationProbeRecovery(cm, stuck, current); err != nil || changed == confirmation {
		t.Fatal("a replacement journal reused the old recovery confirmation")
	}
	stuck.Phase = "claim-create-requested"
	if _, _, err := corootApplicationProbeRecovery(cm, stuck, current); err == nil {
		t.Fatal("a non-probe phase accepted probe recovery")
	}
}
