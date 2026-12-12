package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCorootApplicationCutoverJournalCannotSkipStorageAndPeerProof(t *testing.T) {
	binding, _, _, _ := corootApplicationRebindFixture(t)
	ns := corootApplicationNamespace
	stage := binding.Stage
	stage.Before.Members[0].Pod = benchmarkResource{Name: corootApplication + "-0", Namespace: ns, UID: rustFSFixtureUID(61)}
	digest, err := corootApplicationScope(stage.Before)
	if err != nil {
		t.Fatal(err)
	}
	stage.Confirmation = digest
	plan := corootApplicationCutoverRecord{Run: binding.Run, Source: binding.Source, AttemptRun: binding.Run, AttemptSource: binding.Source,
		Phase: "planned", Executor: "coroot-storage-executor", Stage: stage, Owner: binding.Owner,
		Peer: benchmarkResource{Name: corootApplication + "-1", Namespace: ns, UID: rustFSFixtureUID(62)},
		Process: corootClickHouseProcess{Container: "containerd://" + strings.Repeat("a", 64),
			StartedAt: "2026-12-12T18:00:00Z"},
	}
	fenced := plan
	fenced.Phase = "fences-ready"
	fenced.PodFence = benchmarkFenceReceipt{PolicyUID: rustFSFixtureUID(63), BindingUID: rustFSFixtureUID(64)}
	fenced.ClaimFence = benchmarkFenceReceipt{PolicyUID: rustFSFixtureUID(65), BindingUID: rustFSFixtureUID(66)}
	evicting := fenced
	evicting.Phase, evicting.StopRequestedAt = "eviction-requested", "2026-12-12T18:10:00Z"
	stopped := evicting
	stopped.Phase = "original-stopped"
	copying := stopped
	copying.Phase = "copy-pod-created"
	copying.CopyPod = benchmarkResource{Name: corootApplicationCopyPodPrefix + plan.Run, Namespace: ns, UID: rustFSFixtureUID(67)}
	copying.CopyPolicy = benchmarkResource{Name: corootApplicationCopyIsolation.Prefix + plan.Run, Namespace: ns, UID: rustFSFixtureUID(68)}
	copying.CopyGate = benchmarkResource{Name: corootApplicationCopyGatePrefix + plan.Run, Namespace: ns, UID: rustFSFixtureUID(69)}
	permitted := copying
	permitted.Phase = "copy-permitted"
	permitted.Isolation = corootClickHouseIsolationReceipt{Datapath: strings.Repeat("a", 64), PolicyRevision: 20, EndpointRevision: 19}
	copied := permitted
	copied.Phase, copied.Checksum = "copy-verified", strings.Repeat("b", 64)
	released := copied
	released.Phase = "storage-released"
	replacement := released
	replacement.Phase = "replacement-created"
	replacement.Replacement = benchmarkResource{Name: stage.Before.Members[0].Source.Claim, Namespace: ns, UID: rustFSFixtureUID(70)}
	bound := replacement
	bound.Phase = "destination-bound"
	serving := bound
	serving.Phase = "serving-v2"
	serving.Serving = benchmarkResource{Name: corootApplication + "-0", Namespace: ns, UID: rustFSFixtureUID(71)}
	sequence := []corootApplicationCutoverRecord{plan, fenced, evicting, stopped, copying, permitted, copied, released, replacement, bound, serving}
	for i := 1; i < len(sequence); i++ {
		if !sequence[i-1].canAdvance(sequence[i]) {
			t.Fatalf("the verified %s phase could not advance to %s", sequence[i-1].Phase, sequence[i].Phase)
		}
		if i >= 2 && sequence[i-2].canAdvance(sequence[i]) {
			t.Fatalf("the journal skipped the required %s phase", sequence[i-1].Phase)
		}
	}
	changed := copied
	changed.Peer.UID = rustFSFixtureUID(72)
	if permitted.canAdvance(changed) {
		t.Fatal("the recorded serving peer can change during proof")
	}
	changed = copied
	changed.Checksum = ""
	if permitted.canAdvance(changed) {
		t.Fatal("a copy advanced without the authenticated checksum")
	}
	changed = serving
	changed.Replacement.UID = stage.Before.Members[0].Source.ClaimUID
	if bound.canAdvance(changed) {
		t.Fatal("the original provider claim was accepted as the V2 replacement")
	}
	raw, err := json.Marshal(copied)
	if err != nil {
		t.Fatal(err)
	}
	cm := object{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": object{"name": copied.name(), "namespace": "longhorn-system", "uid": rustFSFixtureUID(73), "resourceVersion": "8",
			"annotations": object{corootApplicationCopyOwner: copied.Run + ":" + copied.Source}},
		"data": object{"record": string(raw)}}
	observed, err := readCorootApplicationCutoverRecord(cm, 0)
	if err != nil || observed != copied {
		t.Fatalf("the durable cutover record did not round-trip: %v", err)
	}
	if _, err := readCorootApplicationCutoverRecord(cm, 1); err == nil {
		t.Fatal("the record for one ordinal was accepted for its peer")
	}
}
