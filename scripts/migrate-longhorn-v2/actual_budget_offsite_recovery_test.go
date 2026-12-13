package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
)

func actualBudgetOffsiteRecoveryFixture(t *testing.T) actualBudgetOffsiteAttempt {
	t.Helper()
	archived, backup := actualBudgetOffsiteFixture()
	o := actualBudgetOffsiteObservation{Archived: archived, Backup: backup}
	o.Claim.UID, o.PV.UID, o.Volume.UID = archived.Pod.UID, archived.Pod.UID, archived.Pod.UID
	digest, err := keeperTemplateSHA(o)
	if err != nil {
		t.Fatal(err)
	}
	a := actualBudgetOffsiteAttempt{Run: "12345678901", Source: strings.Repeat("a", 40), Confirmation: digest,
		Executor: "maintenance-executor", HelperDigest: strings.Repeat("b", 64), Observation: o}
	assets, err := a.expectedAssets()
	if err != nil {
		t.Fatal(err)
	}
	for i, asset := range assets {
		a.Assets = append(a.Assets, benchmarkResource{
			Name: text(asset.desired, "metadata", "name"), Namespace: text(asset.desired, "metadata", "namespace"),
			UID: fmt.Sprintf("12345678-9abc-4def-8123-%012d", i+1),
		})
	}
	return a
}

func TestActualBudgetOffsiteRecoveryBindsExactFailedFirstAttempt(t *testing.T) {
	a := actualBudgetOffsiteRecoveryFixture(t)
	request := actualBudgetOffsiteRecoveryRequest{Run: a.Run, Source: a.Source, Confirmation: a.Confirmation}
	payload, err := a.payload()
	if err != nil {
		t.Fatal(err)
	}
	journal := object{"apiVersion": "v1", "kind": "ConfigMap", "metadata": object{
		"name": actualBudgetOffsiteAttemptPrefix + a.Run, "namespace": "longhorn-system", "resourceVersion": "10",
		"uid": "12345678-9abc-4def-8123-456789012345", "labels": object{"velero.io/exclude-from-backup": "true"},
		"annotations": object{actualBudgetReplayOwner: a.Run + ":" + a.Source},
	}, "data": object{"record": payload}}
	run := object{"id": 12345678901, "status": "completed", "conclusion": "cancelled", "head_sha": a.Source,
		"head_branch": "main", "event": "workflow_dispatch", "run_attempt": 1, "path": ".github/workflows/prepare-longhorn-v2-node.yaml"}
	check := func(request actualBudgetOffsiteRecoveryRequest, expectedReads int, allowed bool) {
		t.Helper()
		reads := 0
		c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
			reads++
			switch {
			case data == nil && program == "gh" && slices.Equal(args, []string{"api", "repos/devantler-tech/platform/actions/runs/" + a.Run + "/attempts/1"}):
				return json.Marshal(run)
			case data == nil && program == "kubectl" && slices.Equal(args, []string{
				"--context=admin@prod", "--request-timeout=20s", "get", "configmap", actualBudgetOffsiteAttemptPrefix + a.Run, "--output=json", "--namespace=longhorn-system",
			}):
				return json.Marshal(journal)
			default:
				t.Fatalf("unexpected recovery request %s %v", program, args)
				return nil, nil
			}
		}}
		j, err := readInterruptedActualBudgetOffsite(t.Context(), c, request)
		if (err == nil) != allowed || reads != expectedReads || allowed && (j.Attempt.Run != a.Run || j.Attempt.Source != a.Source) {
			t.Fatalf("allowed=%t reads=%d; want allowed=%t reads=%d: %v", err == nil, reads, allowed, expectedReads, err)
		}
	}
	check(request, 2, true)
	run["conclusion"] = "success"
	check(request, 1, false)
	run["status"], run["conclusion"] = "in_progress", "failure"
	check(request, 1, false)
	run["status"] = "completed"
	request.Confirmation = strings.Repeat("e", 64)
	check(request, 2, false)
	request.Confirmation = a.Confirmation
	valueObject(journal, "data")["record"] = " " + payload
	check(request, 2, false)
}

func TestActualBudgetOffsiteRecoveryRequiresStoppedExactTransfer(t *testing.T) {
	a := actualBudgetOffsiteRecoveryFixture(t)
	expected, err := a.expectedAssets()
	if err != nil {
		t.Fatal(err)
	}
	desired := expected[len(expected)-1].desired
	restore := maps.Clone(desired)
	meta, spec := maps.Clone(valueObject(restore, "metadata")), maps.Clone(valueObject(restore, "spec"))
	restoreID, claimID := a.asset("restore"), a.asset("claim")
	meta["uid"], meta["resourceVersion"] = restoreID.UID, "10"
	spec["excludedResources"] = append(slices.Clone(spec["excludedResources"].([]any)), "nodes", "events", "events.events.k8s.io",
		"backups.velero.io", "restores.velero.io", "resticrepositories.velero.io", "csinodes.storage.k8s.io",
		"volumeattachments.storage.k8s.io", "backuprepositories.velero.io")
	restore["metadata"], restore["spec"], restore["status"] = meta, spec, object{"phase": "PartiallyFailed"}
	transfer := object{"apiVersion": "velero.io/v1", "kind": "PodVolumeRestore", "metadata": object{
		"name": "download", "namespace": "velero", "resourceVersion": "2", "uid": "abcd5678-9abc-4def-8123-456789012345",
		"labels":          object{"velero.io/restore-name": restoreID.Name, "velero.io/restore-uid": restoreID.UID, "velero.io/pvc-uid": claimID.UID},
		"ownerReferences": []any{object{"apiVersion": "velero.io/v1", "kind": "Restore", "controller": true, "name": restoreID.Name, "uid": restoreID.UID}},
	}, "spec": object{"pod": object{"name": a.Observation.Archived.Pod.Name, "namespace": claimID.Namespace},
		"sourceNamespace": actualBudgetNamespace, "uploaderType": "kopia", "volume": "data",
		"snapshotID": a.Observation.Backup.Snapshot, "backupStorageLocation": a.Observation.Backup.Location.Name},
		"status": object{"phase": "Failed"}}
	if !actualBudgetOffsiteTransfersStopped(a, desired, restore, []object{transfer}) {
		t.Fatal("terminal transfer refused")
	}
	if actualBudgetOffsiteTransfersStopped(a, desired, restore, []object{transfer, transfer}) ||
		actualBudgetOffsiteTransfersStopped(a, desired, nil, []object{}) {
		t.Fatal("duplicate transfer or missing Restore admitted before retirement intent")
	}
	valueObject(transfer, "status")["phase"] = "InProgress"
	if actualBudgetOffsiteTransfersStopped(a, desired, restore, []object{transfer}) {
		t.Fatal("an in-progress transfer was admitted")
	}
	valueObject(transfer, "status")["phase"] = "Failed"
	valueObject(transfer, "spec")["snapshotID"] = strings.Repeat("d", 32)
	if actualBudgetOffsiteTransfersStopped(a, desired, restore, []object{transfer}) {
		t.Fatal("a foreign archive was admitted")
	}
	a.Recovery = &actualBudgetOffsiteRetirement{}
	if !actualBudgetOffsiteTransfersStopped(a, desired, nil, []object{}) ||
		actualBudgetOffsiteTransfersStopped(a, desired, nil, []object{transfer}) {
		t.Fatal("retry must verify absence of the Restore and its transfer")
	}
}

func TestActualBudgetOffsiteRecoveryCannotRecordTheServingBackend(t *testing.T) {
	a := actualBudgetOffsiteRecoveryFixture(t)
	name := "pvc-" + a.asset("claim").UID
	receipt := actualBudgetOffsiteRetirement{
		PV:     benchmarkResource{Name: name, UID: "12345678-9abc-4def-8123-456789012340"},
		Volume: benchmarkResource{Name: name, Namespace: "longhorn-system", UID: "12345678-9abc-4def-8123-456789012341"},
	}
	a.Recovery = &receipt
	if _, err := a.payload(); err != nil {
		t.Fatal(err)
	}
	completed := receipt
	completed.Complete = true
	if !completed.completes(receipt) {
		t.Fatal("exact receipt could not be completed")
	}
	receipt.PV.UID = a.Observation.PV.UID
	if _, err := a.payload(); err == nil || completed.completes(receipt) {
		t.Fatal("journal admitted the serving PV UID")
	}
}
