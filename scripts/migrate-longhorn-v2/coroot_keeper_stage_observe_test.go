package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestKeeperStageObservationRequiresTheOriginalPrecopyReceipt(t *testing.T) {
	input := keeperStageRetirementInput{
		Ordinal: 1, Run: "431", Source: strings.Repeat("a", 40), ArchiveUID: "b5e7cc19-14cb-41aa-8d49-980285af0bed",
	}
	stage := benchmarkResource{corootKeeperStagingPrefix + input.Run, corootKeeperNamespace, "dee1be27-27da-4dae-ad83-ae7e6ed69510"}
	record := corootKeeperCutoverRecord{
		Version: 1, Input: corootKeeperCutoverInput{Ordinal: input.Ordinal}, Run: input.Run, Source: input.Source, Phase: keeperOriginalPreserved,
		StagedClaim: stage, StagePod: benchmarkResource{corootKeeperStagePodPrefix + input.Run, corootKeeperNamespace, "b78c0d61-88ac-43f3-93ca-3f986159aa3e"},
		RollbackStaging: corootKeeperRetainedStage{
			PV:     benchmarkResource{"pvc-" + stage.UID, "", "ce7d9793-7d25-4810-a0ff-9fab07b64f72"},
			Volume: benchmarkResource{"pvc-" + stage.UID, "longhorn-system", "23a0d4c8-759a-428c-9c88-29945f81a6dd"},
		},
	}
	for _, trial := range []struct {
		name        string
		change      func(*corootKeeperCutoverRecord, object)
		wantAllowed bool
	}{
		{name: "owned first-stage residual", wantAllowed: true},
		{name: "copy already started", change: func(r *corootKeeperCutoverRecord, _ object) { r.CopyPod.UID = r.StagePod.UID }},
		{name: "storage was already verified before copy", change: func(r *corootKeeperCutoverRecord, _ object) { r.StagedFreeBytes = 1 }},
		{name: "different staged backend", change: func(r *corootKeeperCutoverRecord, _ object) { r.RollbackStaging.Volume.Name = "unrelated" }},
		{name: "two assets carry one identity", change: func(r *corootKeeperCutoverRecord, _ object) { r.RollbackStaging.Volume.UID = r.StagedClaim.UID }},
		{name: "mutable archive", change: func(_ *corootKeeperCutoverRecord, receipt object) { receipt["immutable"] = false }},
		{name: "replaced archive", change: func(_ *corootKeeperCutoverRecord, receipt object) {
			valueObject(receipt, "metadata")["uid"] = "23a0d4c8-759a-428c-9c88-29945f81a6dd"
		}},
	} {
		t.Run(trial.name, func(t *testing.T) {
			observed := record
			archive := object{
				"apiVersion": "v1", "kind": "ConfigMap", "immutable": true,
				"metadata": object{"name": input.archiveName(), "namespace": "longhorn-system", "uid": input.ArchiveUID, "resourceVersion": "14"},
				"data":     object{"originalJournalUID": "7ef7ab60-72ac-46cd-8e15-32a879dd70a8"},
			}
			if trial.change != nil {
				trial.change(&observed, archive)
			}
			raw, err := json.Marshal(observed)
			if err != nil {
				t.Fatal(err)
			}
			valueObject(archive, "data")["record"] = string(raw)
			_, err = bindUnwrittenKeeperStage(archive, input)
			if (err == nil) != trial.wantAllowed {
				t.Fatalf("stage verification allowed=%v, want %v: %v", err == nil, trial.wantAllowed, err)
			}
		})
	}
}

func TestKeeperStageReadScopeRefusesMutationAndForeignNamespace(t *testing.T) {
	input := keeperStageRetirementInput{Ordinal: 1, Run: "431"}
	prefix := []string{"--context=admin@prod", "--request-timeout=20s"}
	for _, trial := range []struct {
		args []string
		want bool
	}{
		{[]string{"get", "configmap", input.archiveName(), "--output=json", "--namespace=longhorn-system"}, true},
		{[]string{"get", "configmap", corootKeeperJournalName(1), "--output=json", "--namespace=longhorn-system"}, false},
		{[]string{"get", "persistentvolumeclaim", corootKeeperStagingPrefix + input.Run, "--output=json", "--namespace=foreign"}, false},
		{[]string{"get", "persistentvolumes", "--output=json"}, true},
		{[]string{"get", "persistentvolumeclaims", "--output=json", "--all-namespaces"}, true},
		{[]string{"get", "persistentvolumeclaims", "--output=json", "--namespace=foreign"}, false},
		{[]string{"get", "enginefrontends.longhorn.io", "--output=json", "--namespace=longhorn-system"}, true},
		{[]string{"delete", "configmap", input.archiveName(), "--output=json", "--namespace=longhorn-system"}, false},
		{[]string{"get", "secret", "unrelated", "--output=json", "--namespace=longhorn-system"}, false},
	} {
		if got := keeperStageKubeReadAllowed(input, append(prefix, trial.args...)); got != trial.want {
			t.Errorf("%v allowed=%t, want %t", trial.args, got, trial.want)
		}
	}
}

func TestKeeperStageObservationRequiresExclusiveBinding(t *testing.T) {
	claim := benchmarkResource{"keeper-stage", corootKeeperNamespace, "dee1be27-27da-4dae-ad83-ae7e6ed69510"}
	target := corootKeeperRetainedStage{
		PV:     benchmarkResource{"pvc-" + claim.UID, "", "ce7d9793-7d25-4810-a0ff-9fab07b64f72"},
		Volume: benchmarkResource{"pvc-" + claim.UID, "longhorn-system", "23a0d4c8-759a-428c-9c88-29945f81a6dd"},
	}
	for _, trial := range []struct {
		name       string
		extraPV    object
		extraClaim object
		omitPV     bool
	}{
		{name: "only original binding"},
		{name: "original PV missing from complete list", omitPV: true},
		{name: "another PV aliases backend", extraPV: object{"csi": object{"volumeHandle": target.Volume.Name}}},
		{name: "another PV references claim name", extraPV: object{"claimRef": object{"namespace": claim.Namespace, "name": claim.Name}}},
		{name: "another PV references claim UID", extraPV: object{"claimRef": object{"uid": claim.UID}}},
		{name: "another namespace requests original PV", extraClaim: object{"volumeName": target.PV.Name}},
	} {
		t.Run(trial.name, func(t *testing.T) {
			pvs := []object{{
				"metadata": object{"name": target.PV.Name, "uid": target.PV.UID},
				"spec": object{
					"csi":      object{"volumeHandle": target.Volume.Name},
					"claimRef": object{"name": claim.Name, "namespace": claim.Namespace, "uid": claim.UID},
				},
			}}
			if trial.omitPV {
				pvs = []object{}
			}
			claims := []object{{
				"metadata": object{"name": claim.Name, "namespace": claim.Namespace, "uid": claim.UID},
				"spec":     object{"volumeName": target.PV.Name},
			}}
			if trial.extraPV != nil {
				pvs = append(pvs, object{"metadata": object{"name": "another-pv"}, "spec": trial.extraPV})
			}
			if trial.extraClaim != nil {
				claims = append(claims, object{"metadata": object{"name": "another-claim", "namespace": "other"}, "spec": trial.extraClaim})
			}
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if data != nil || program != "kubectl" || !keeperStageKubeReadAllowed(keeperStageRetirementInput{}, args) {
					t.Fatalf("unexpected command: %s %v", program, args)
				}
				if args[3] == "persistentvolumes" {
					return json.Marshal(object{"items": pvs})
				}
				return json.Marshal(object{"items": claims})
			}}
			err := verifyKeeperStageExclusiveBinding(t.Context(), c, claim, target)
			want := trial.extraPV == nil && trial.extraClaim == nil && !trial.omitPV
			if (err == nil) != want {
				t.Fatalf("binding accepted=%v, want %v: %v", err == nil, want, err)
			}
		})
	}
}
