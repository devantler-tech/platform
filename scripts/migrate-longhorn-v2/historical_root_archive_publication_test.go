package main

import (
	"strings"
	"testing"
	"time"
)

func TestHistoricalRootPublicationBindsStagedArchiveIdentities(t *testing.T) {
	a, err := newReleasedV1ArchiveAssets("1234", strings.Repeat("a", 40), historicalRootArchiveWorker, historicalRootArchiveCapacity)
	if err != nil {
		t.Fatal(err)
	}
	ns := a.scope()
	proof := historicalRootArchiveProof{Run: "12345", Source: a.source, Job: "67890", Digest: strings.Repeat("b", 64)}
	proof.Binding = historicalCommitment(historicalRootLookup, historicalRootPlan, proof.Run, proof.Source, proof.Job, proof.Digest)
	uid := "11111111-1111-4111-8111-111111111111"
	pv := "pvc-22222222-2222-4222-8222-222222222222"
	policy := text(a.isolation().denyPolicy(a.run, a.source, releasedV1ArchiveOwner), "metadata", "name")
	d := historicalRootDestination{
		Assets: a, Intent: benchmarkResource{Name: historicalRootArchiveIntentName, Namespace: historicalRootArchiveSystem, UID: uid},
		Namespace: benchmarkResource{Name: ns, UID: uid}, Claim: benchmarkResource{Name: releasedV1ArchiveDestination, Namespace: ns, UID: uid},
		Script: benchmarkResource{Name: historicalRootArchiveScript, Namespace: ns, UID: uid},
		Pod:    benchmarkResource{Name: historicalRootArchivePod, Namespace: ns, UID: uid},
		PV:     benchmarkResource{Name: pv, UID: uid}, V2: benchmarkResource{Name: pv, Namespace: historicalRootArchiveSystem, UID: uid},
		Policy: benchmarkResource{Name: policy, Namespace: ns, UID: uid},
	}
	for _, trial := range []struct {
		name   string
		change func(object)
	}{
		{name: "exact staged receipt"},
		{name: "foreign intent", change: func(o object) { valueObject(o, "data")["intent-uid"] = "33333333-3333-4333-8333-333333333333" }},
		{name: "foreign owner", change: func(o object) { valueObject(o, "metadata", "annotations")[releasedV1ArchiveOwner] = "foreign" }},
		{name: "changed snapshot", change: func(o object) { valueObject(o, "data")["digest"] = strings.Repeat("c", 64) }},
		{name: "mutable evidence", change: func(o object) { o["immutable"] = false }},
		{name: "wrong backend", change: func(o object) { valueObject(o, "data")["volume-name"] = "pvc-33333333-3333-4333-8333-333333333333" }},
		{name: "missing claim", change: func(o object) { delete(valueObject(o, "data"), "claim-uid") }},
	} {
		t.Run(trial.name, func(t *testing.T) {
			seen := d.stagedRecord(proof)
			valueObject(seen, "metadata")["uid"] = uid
			valueObject(seen, "metadata")["resourceVersion"] = "42"
			if trial.change != nil {
				trial.change(seen)
			}
			bound, err := bindHistoricalRootStagedDestination(a, proof, d.Intent, seen)
			if trial.change == nil {
				if err != nil || bound.Claim != d.Claim || bound.PV != d.PV || bound.V2 != d.V2 || bound.Policy != d.Policy {
					t.Fatalf("bound destination = %+v, err = %v", bound, err)
				}
			} else if err == nil {
				t.Fatal("foreign staged receipt admitted")
			}
		})
	}
}

func TestHistoricalRootPublicationRequiresDetachedStageVerdict(t *testing.T) {
	step := historicalRootJobStep{
		StartedAt:   time.Date(2026, 12, 14, 5, 10, 0, 0, time.UTC),
		CompletedAt: time.Date(2026, 12, 14, 5, 10, 10, 0, time.UTC),
	}
	expected := "12345 binding_sha256=" + strings.Repeat("a", 64)
	stamp := "2026-12-14T05:10:08.046242Z "
	line := historicalRootStagedMarker + "STAGED engine=v2 attachment=DETACHED run=" + expected
	if got, err := readHistoricalRootStepVerdict([]byte(stamp+line+"\n"), step, historicalRootStagedMarker, historicalRootStagedLine); err != nil || got != expected {
		t.Fatalf("read staged verdict = %q, err = %v", got, err)
	}
	for _, corrupt := range []string{
		stamp + strings.Replace(line, "attachment=DETACHED", "attachment=ATTACHED", 1),
		stamp + strings.Replace(line, "STAGED", "REOPENED", 1),
		stamp + line + "\n" + stamp + line,
		"2026-12-14T05:10:11Z " + line,
	} {
		if got, err := readHistoricalRootStepVerdict([]byte(corrupt), step, historicalRootStagedMarker, historicalRootStagedLine); err == nil || got != "" {
			t.Fatalf("accepted malformed staged verdict %q, err = %v", got, err)
		}
	}
}
