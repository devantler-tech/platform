package main

import (
	"strings"
	"testing"
)

func TestCorootApplicationRebindPreservesNativeRetention(t *testing.T) {
	record, original, target, backend := corootApplicationRebindFixture(t)
	claim, err := record.replacement(original, target, backend)
	if err != nil {
		t.Fatal(err)
	}
	old := record.Stage.Before.Members[record.Stage.Ordinal].Source
	if text(claim, "metadata", "name") != old.Claim || text(claim, "spec", "storageClassName") != "longhorn-v2" ||
		text(claim, "spec", "resources", "requests", "storage") != "10Gi" ||
		text(claim, "spec", "volumeName") != record.Stage.PV.Name {
		t.Fatal("the workload name and measured source capacity must use only the copied volume")
	}
	newUID := "88888888-8888-4888-8888-888888888888"
	valueObject(claim, "metadata")["uid"], valueObject(claim, "metadata")["resourceVersion"] = newUID, "23"
	claim["status"] = object{"phase": "Pending"}
	complete, patch, err := record.step(original, target, backend, claim)
	if err != nil || complete || len(patch) != 3 || text(patch[0], "value") != record.Stage.Claim.UID ||
		text(patch[2], "value", "uid") != newUID {
		t.Fatalf("the replacement did not safeguard the original staged claimRef: %v", err)
	}
	valueObject(target, "spec")["claimRef"] = patch[2]["value"]
	complete, patch, err = record.step(original, target, backend, claim)
	if err != nil || complete || len(patch) != 0 {
		t.Fatalf("the applied patch was not recognized before native binding: %v", err)
	}
	valueObject(target, "status")["phase"], valueObject(claim, "status")["phase"] = "Bound", "Bound"
	complete, patch, err = record.step(original, target, backend, claim)
	if err != nil || !complete || len(patch) != 0 || text(original, "spec", "claimRef", "uid") != old.ClaimUID {
		t.Fatalf("the V2 binding did not preserve the provider rollback claimRef: %v", err)
	}
}

func TestCorootApplicationClaimReleaseRequiresOriginalRetainBinding(t *testing.T) {
	r, original, _, _ := corootApplicationRebindFixture(t)
	target := (corootApplicationCutoverRecord{Stage: r.Stage}).claimReleaseTargets()[0]
	if !target.matches(nil, original) {
		t.Fatal("the exact Released provider volume did not preserve its original reference")
	}
	claim := object{
		"apiVersion": "v1", "kind": "PersistentVolumeClaim",
		"metadata": object{"name": target.claim.Name, "namespace": target.claim.Namespace, "uid": target.claim.UID, "resourceVersion": "7"},
		"spec":     object{"volumeName": target.pv.Name, "storageClassName": target.class},
		"status":   object{"phase": "Bound"},
	}
	valueObject(original, "status")["phase"] = "Bound"
	if !target.matches(claim, original) || target.matches(nil, original) {
		t.Fatal("the still-Bound provider volume must have its exact claim")
	}
	valueObject(claim, "metadata")["uid"] = rustFSFixtureUID(78)
	if target.matches(claim, original) {
		t.Fatal("a replacement claim cannot inherit release authority")
	}
	valueObject(original, "status")["phase"] = "Released"
	valueObject(original, "spec")["persistentVolumeReclaimPolicy"] = "Delete"
	if target.matches(nil, original) {
		t.Fatal("release would not preserve the provider volume")
	}
}

func TestCorootApplicationRebindRejectsUnqualifiedStorage(t *testing.T) {
	for _, trial := range []struct {
		name string
		edit func(record *corootApplicationRebind, original, target, backend object)
	}{
		{"no verified payload", func(r *corootApplicationRebind, _, _, _ object) { r.Checksum = "" }},
		{"source changed reclaim policy", func(_ *corootApplicationRebind, original, _, _ object) {
			valueObject(original, "spec")["persistentVolumeReclaimPolicy"] = "Delete"
		}},
		{"foreign target claimant", func(_ *corootApplicationRebind, _, target, _ object) {
			valueObject(target, "spec", "claimRef")["uid"] = "88888888-8888-4888-8888-888888888888"
		}},
		{"target still attached", func(_ *corootApplicationRebind, _, _, backend object) {
			valueObject(backend, "status")["state"] = "attached"
		}},
		{"fewer than three backing replicas", func(_ *corootApplicationRebind, _, _, backend object) {
			valueObject(backend, "spec")["numberOfReplicas"] = float64(2)
		}},
	} {
		t.Run(trial.name, func(t *testing.T) {
			record, original, target, backend := corootApplicationRebindFixture(t)
			trial.edit(&record, original, target, backend)
			if claim, err := record.replacement(original, target, backend); err == nil || claim != nil {
				t.Fatal("an unsafe replacement claim was produced")
			}
		})
	}
}

func corootApplicationRebindFixture(t *testing.T) (corootApplicationRebind, object, object, object) {
	t.Helper()
	base, original, target, backend := clickHouseRebindFixture()
	base.OriginalClaim.Name = "data-coroot-coroot-0"
	base.OriginalPV.Name = "pvc-" + base.OriginalClaim.UID
	base.StagedClaim.Name = corootApplicationStageClaimPrefix + base.StageRun
	for _, fixture := range []struct {
		pv          object
		name, claim string
	}{
		{original, base.OriginalPV.Name, base.OriginalClaim.Name},
		{target, base.DestinationPV.Name, base.StagedClaim.Name},
	} {
		valueObject(fixture.pv, "metadata")["name"] = fixture.name
		valueObject(fixture.pv, "spec", "claimRef")["name"] = fixture.claim
		valueObject(fixture.pv, "spec", "capacity")["storage"] = corootApplicationVolumeSize
		valueObject(fixture.pv, "spec", "csi")["fsType"] = "ext4"
	}
	valueObject(backend, "spec")["size"] = "10737418240"
	ns := corootApplicationNamespace
	before := corootApplicationSources{
		Controller: benchmarkResource{Name: corootApplication, Namespace: ns, UID: "a0000000-0000-0000-0000-000000000001"},
		Budget:     benchmarkResource{Name: corootApplication, Namespace: ns, UID: "a0000000-0000-0000-0000-000000000002"},
		Service:    benchmarkResource{Name: corootApplication, Namespace: ns, UID: "a0000000-0000-0000-0000-000000000003"},
		Members: [2]corootApplicationMember{{Node: benchmarkResource{Name: "prod-worker-1"}, Source: providerVolumeClaim{
			Claim: base.OriginalClaim.Name, ClaimUID: base.OriginalClaim.UID, Namespace: ns,
			PV: base.OriginalPV.Name, PVUID: base.OriginalPV.UID, Handle: base.ProviderID, RequestedBytes: 2 * recoveryGiB,
		}}},
	}
	confirmation, err := corootApplicationScope(before)
	if err != nil {
		t.Fatal(err)
	}
	stage := corootApplicationStageRecord{Run: base.StageRun, Source: base.Source, AttemptRun: base.StageRun, AttemptSource: base.Source,
		Confirmation: confirmation, Phase: "staged-detached", Before: before, Claim: base.StagedClaim,
		Pod: benchmarkResource{Name: "coroot-app-stage-" + base.StageRun, Namespace: ns, UID: "a0000000-0000-0000-0000-000000000004"},
		PV:  base.DestinationPV, Volume: base.Destination, FreeBytes: 9 * recoveryGiB}
	return corootApplicationRebind{Run: base.Run, Source: base.Source, Checksum: strings.Repeat("a", 64),
		Stage: stage, Owner: base.Coroot}, original, target, backend
}
