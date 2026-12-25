package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestOpenBaoStageRetirementRequiresSupersededCopy(t *testing.T) {
	tests := []struct {
		name         string
		change       func(old, serving *openBaoPairRecord, history *[]openBaoPairRecord)
		want         bool
		omitArchived bool
	}{
		{name: "superseded partial copy", want: true},
		{name: "serving pair has not resumed", change: func(_, current *openBaoPairRecord, _ *[]openBaoPairRecord) {
			current.Phase, current.Replacement = openBaoPairRebound, benchmarkResource{}
		}},
		{name: "original provider identity changed", change: func(old, _ *openBaoPairRecord, _ *[]openBaoPairRecord) {
			old.Plan.Original.Disks[0].ProviderHandle = "90000000"
			old.Destinations[0].Source = old.Plan.Original.Disks[0]
			old.Plan.Input.Digest, _ = openBaoProviderStorageDigest(old.Plan.Original)
		}},
		{name: "retained stage was reused elsewhere", change: func(old, _ *openBaoPairRecord, history *[]openBaoPairRecord) {
			reused := openBaoStageRetirementFixture(t, "303", 900, false)
			reused.Plan.StagingRun, reused.Plan.StagingSource = old.Plan.Run, old.Plan.Source
			for index := range reused.Destinations {
				reused.Destinations[index] = old.Destinations[index]
				reused.Destinations[index].Run, reused.Destinations[index].StagingRun = reused.Plan.Run, old.Plan.Run
				reused.StageAssets[index] = old.StageAssets[index]
			}
			*history = append(*history, reused)
		}},
		{name: "planned reuse prevents retiring the reservation", change: func(old, _ *openBaoPairRecord, history *[]openBaoPairRecord) {
			plan := old.Plan
			plan.Run, plan.StagingRun, plan.StagingSource = "303", old.Plan.Run, old.Plan.Source
			*history = append(*history, openBaoPairRecord{
				Plan: plan, Phase: openBaoPairPlanned,
				StageAssets: [3]benchmarkResource{old.StageAssets[0], old.StageAssets[1]},
			})
		}},
		{name: "history is missing the archived attempt", omitArchived: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prior := openBaoStageRetirementFixture(t, "101", 100, false)
			serving := openBaoStageRetirementFixture(t, "202", 500, true)
			var other []openBaoPairRecord
			if tt.change != nil {
				other = []openBaoPairRecord{}
				tt.change(&prior, &serving, &other)
			}
			history := append([]openBaoPairRecord{prior, serving}, other...)
			if tt.omitArchived {
				history = history[1:]
			}
			got, err := bindSupersededOpenBaoStage(prior, serving, history)
			if (err == nil) != tt.want || (tt.want && got != prior.Destinations) {
				t.Fatalf("destination selection accepted=%v, want %v (%v)", err == nil, tt.want, err)
			}
		})
	}
}

func openBaoStageRetirementFixture(t *testing.T, run string, start int, ready bool) openBaoPairRecord {
	t.Helper()
	plan := openBaoPairPlanFixture(t)
	plan.Run = run
	identity := func(name, namespace string, slot int) benchmarkResource {
		return benchmarkResource{Name: name, Namespace: namespace, UID: fmt.Sprintf("bc20955a-c034-4cac-af24-%012d", start+slot)}
	}
	record := openBaoPairRecord{Plan: plan, Phase: openBaoPairStaged, Evicting: true, RolledBack: !ready, FenceUser: "fixture-admin"}
	for index, name := range []string{"data", "audit"} {
		claim := identity("lh-openbao-staging-"+name+"-"+run, openBaoNamespace, index)
		pv := identity("pvc-"+claim.UID, "", 2+index)
		record.StageAssets[index] = claim
		record.Destinations[index] = openBaoStorageRebind{Source: plan.Original.Disks[index], StagingClaim: claim, DestinationPV: pv,
			DestinationVolume: identity(pv.Name, "longhorn-system", 4+index), Run: run, SourceSHA: plan.Source}
		if ready {
			record.Successors[index] = identity(plan.Original.Disks[index].PVC.Name, openBaoNamespace, 6+index)
		}
	}
	record.StageAssets[2] = identity("lh-openbao-stage-"+run, openBaoNamespace, 8)
	for index, name := range []string{"storage", "storage", "claims", "claims"} {
		record.FenceAssets[index] = identity("lh-openbao-"+name+"-"+run, "", 9+index)
	}
	for index, name := range []string{openBaoCopyIsolation.Prefix, openBaoCopyGatePrefix, "lh-openbao-copy-"} {
		record.CopyAssets[index] = identity(name+run, openBaoNamespace, 13+index)
	}
	if ready {
		record.Phase, record.CopyPod = openBaoPairReady, record.CopyAssets[2]
		record.Replacement = identity(plan.Input.Member, openBaoNamespace, 16)
	}
	if !record.valid() {
		t.Fatal("invalid staging retirement fixture")
	}
	return record
}

func TestOpenBaoStageRetirementBindsAuthoritativeJournalNames(t *testing.T) {
	prior := openBaoStageRetirementFixture(t, "101", 100, false)
	serving := openBaoStageRetirementFixture(t, "202", 500, true)
	active := openBaoPairJournalName(serving.Plan.Input.Member)
	journal := func(name string, record openBaoPairRecord, uid string) object {
		payload, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		return object{"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": object{"name": name, "namespace": openBaoPairJournalNamespace, "uid": uid, "resourceVersion": "1",
				"annotations": object{openBaoCopyFenceOwner: record.Plan.Run + ":" + record.Plan.Source}},
			"data": object{"record": string(payload)}}
	}
	for _, tt := range []struct {
		name, archivedName string
		want               bool
	}{
		{"archived and current journals", active + "-attempt-101", true},
		{"archive under another run", active + "-attempt-123", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			records := []object{
				journal(tt.archivedName, prior, "75cf2172-d2fe-4c48-80a3-4ba8506d7f0e"),
				journal(active, serving, "d08aef10-cae5-4db4-bf12-1d9032e3bf6b"),
			}
			got, err := bindSupersededOpenBaoJournals(records, serving.Plan.Input.Member, prior.Plan.Run)
			if (err == nil) != tt.want || (tt.want && (got.destinations != prior.Destinations || got.serving != serving)) {
				t.Fatalf("journal binding accepted=%v, want %v (%v)", err == nil, tt.want, err)
			}
		})
	}
}

func TestOpenBaoStageRetirementFencesOnlyTheRecordedStagingStorage(t *testing.T) {
	record := openBaoStageRetirementFixture(t, "101", 100, false)
	destination := record.Destinations[0]
	policies, err := openBaoStageRetirementFences(destination)
	if err != nil || len(policies) != 3 {
		t.Fatalf("want three fences for the staged pair: %v", err)
	}
	for _, policy := range policies {
		raw, err := json.Marshal(policy)
		if err != nil {
			t.Fatal(err)
		}
		for _, protected := range []benchmarkResource{
			destination.Source.PVC, destination.Source.PV, record.Destinations[1].StagingClaim, record.Destinations[1].DestinationPV,
		} {
			if strings.Contains(string(raw), protected.Name) || strings.Contains(string(raw), protected.UID) {
				t.Fatal("the fence names different storage")
			}
		}
		spec := valueObject(policy, "spec")
		conditions := spec["matchConditions"].([]any)
		match := text(conditions[0].(object), "expression")
		if !strings.Contains(match, destination.StagingClaim.Name) || strings.Contains(match, "longhorn-v2") {
			t.Fatal("the fence does not select just the staging claim")
		}
	}
	mismatched := destination
	mismatched.DestinationVolume.Name = record.Destinations[1].DestinationVolume.Name
	if _, err := openBaoStageRetirementFences(mismatched); err == nil {
		t.Fatal("a replacement backend was accepted")
	}
}

func TestOpenBaoStageRetirementRequiresNativeExclusivity(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*openBaoRestartFixture, *openBaoCopyStorage)
		want   bool
	}{
		{name: "both detached staging assets", want: true},
		{name: "other pod references staging", change: func(f *openBaoRestartFixture, storage *openBaoCopyStorage) {
			claim := f.previous.Destinations[0].StagingClaim.Name
			storage.pods = append(storage.pods, object{"spec": object{"volumes": []any{
				object{"persistentVolumeClaim": object{"claimName": claim}},
			}}})
		}},
		{name: "native backend attached", change: func(f *openBaoRestartFixture, _ *openBaoCopyStorage) {
			volume := f.objects["volumes.longhorn.io/"+f.previous.Destinations[1].DestinationVolume.Name]
			valueObject(volume, "status")["state"] = "attached"
		}},
		{name: "PV already switched to Delete", change: func(f *openBaoRestartFixture, _ *openBaoCopyStorage) {
			pv := f.objects["persistentvolumes/"+f.previous.Destinations[1].DestinationPV.Name]
			valueObject(pv, "spec")["persistentVolumeReclaimPolicy"] = "Delete"
		}},
		{name: "another PV aliases the same backend", change: func(f *openBaoRestartFixture, storage *openBaoCopyStorage) {
			backend := f.previous.Destinations[1].DestinationVolume.Name
			storage.pvs = append(storage.pvs, object{"metadata": object{"name": "different-pv"},
				"spec": object{"csi": object{"driver": "driver.longhorn.io", "volumeHandle": backend}}})
		}},
		{name: "another PV reserves the staging claim", change: func(f *openBaoRestartFixture, storage *openBaoCopyStorage) {
			claim := f.previous.Destinations[1].StagingClaim
			storage.pvs = append(storage.pvs, object{"metadata": object{"name": "different-pv"},
				"spec": object{"claimRef": object{"name": claim.Name, "namespace": claim.Namespace}}})
		}},
		{name: "another namespace requests the same PV", change: func(f *openBaoRestartFixture, _ *openBaoCopyStorage) {
			pv := f.previous.Destinations[1].DestinationPV.Name
			f.add("persistentvolumeclaims", object{"metadata": object{"name": "claim-from-another-namespace", "namespace": "other"},
				"spec": object{"volumeName": pv}})
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newOpenBaoRestartFixture(t)
			storage := openBaoCopyStorage{claims: f.list("persistentvolumeclaims"), pvs: f.list("persistentvolumes"),
				pods: f.list("pods"), tickets: f.list("volumeattachments.storage.k8s.io")}
			if tt.change != nil {
				tt.change(f, &storage)
			}
			selection := openBaoStageRetirement{archived: f.previous, destinations: f.previous.Destinations}
			got, err := readBoundOpenBaoRetirementAssets(t.Context(), f.client(t), selection, storage)
			if (err == nil) != tt.want || (tt.want && benchmarkIdentity(got[0].Claim) != f.previous.Destinations[0].StagingClaim) {
				t.Fatalf("native staged assets accepted=%v, want %v (%v)", err == nil, tt.want, err)
			}
		})
	}
}
