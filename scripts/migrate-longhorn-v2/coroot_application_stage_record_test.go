package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
)

func TestCorootApplicationStageCannotSkipCopyPlacementProof(t *testing.T) {
	const run = "71234567890"
	const source = "c60e4d96307e31ac98acb5c4efaee46df1bcacbf"
	const ns = corootApplicationNamespace
	before := corootApplicationSources{
		Controller: benchmarkResource{Name: corootApplication, Namespace: ns, UID: "a0000000-0000-0000-0000-000000000001"},
		Budget:     benchmarkResource{Name: corootApplication, Namespace: ns, UID: "a0000000-0000-0000-0000-000000000002"},
		Service:    benchmarkResource{Name: corootApplication, Namespace: ns, UID: "a0000000-0000-0000-0000-000000000003"},
		Members:    [2]corootApplicationMember{{Node: benchmarkResource{Name: "prod-worker-1"}}},
	}
	confirmation, err := corootApplicationScope(before)
	if err != nil {
		t.Fatal(err)
	}
	initial := corootApplicationStageRecord{
		Run: run, Source: source, AttemptRun: run, AttemptSource: source, Phase: "claim-create-requested", Before: before, Confirmation: confirmation,
	}
	wanted := initial
	wanted.Phase = "probe-create-requested"
	wanted.Claim = benchmarkResource{Name: corootApplicationStageClaimPrefix + run, Namespace: ns, UID: "a0000000-0000-0000-0000-000000000004"}
	started := wanted
	started.Phase = "probe-started"
	started.Pod = benchmarkResource{Name: "coroot-app-stage-" + run, Namespace: ns, UID: "a0000000-0000-0000-0000-000000000005"}
	verified := started
	verified.Phase = "reservation-verified"
	verified.PV = benchmarkResource{Name: "pvc-" + wanted.Claim.UID, UID: "a0000000-0000-0000-0000-000000000006"}
	verified.Volume = benchmarkResource{Name: verified.PV.Name, Namespace: "longhorn-system", UID: "a0000000-0000-0000-0000-000000000007"}
	verified.FreeBytes = 9 * recoveryGiB
	detached := verified
	detached.Phase = "staged-detached"
	if !initial.validate() || !initial.canAdvance(wanted) || !wanted.canAdvance(started) || !started.canAdvance(verified) || !verified.canAdvance(detached) {
		t.Fatal("the sequential reservation cannot advance")
	}
	if initial.canAdvance(started) || wanted.canAdvance(verified) || started.canAdvance(detached) {
		t.Fatal("the reservation skipped a required proof")
	}
	if started.canAdvance(wanted) {
		t.Fatal("a running attempt can replace its own probe")
	}
	retrying := wanted
	retrying.AttemptRun = "71234567891"
	if !started.canAdvance(retrying) {
		t.Fatal("a later verified attempt cannot re-create the destination-only probe")
	}
	wrong := detached
	wrong.PV.UID = "a0000000-0000-0000-0000-000000000008"
	if verified.canAdvance(wrong) {
		t.Fatal("the destination PV was replaced during detachment")
	}
}

func TestCorootApplicationDetachedCopiesRequireQualifiedPlacement(t *testing.T) {
	const name = "pvc-a0000000-0000-0000-0000-000000000004"
	const uid = "a0000000-0000-0000-0000-000000000007"
	const size = "10737418240"
	volume := object{"metadata": object{"name": name, "uid": uid}, "spec": object{"size": size}}
	makeCopies := func() ([]object, []cnpgRecoveryDiskBinding) {
		var replicas []object
		var disks []cnpgRecoveryDiskBinding
		for i := 1; i <= 3; i++ {
			node, disk := fmt.Sprintf("worker-%d", i), fmt.Sprintf("disk-%d", i)
			disks = append(disks, cnpgRecoveryDiskBinding{Node: node, DiskUUID: disk})
			replicas = append(replicas, object{
				"metadata": object{"ownerReferences": []any{object{
					"apiVersion": "longhorn.io/v1beta2", "kind": "Volume", "name": name, "uid": uid,
				}}},
				"spec": object{"volumeName": name, "volumeSize": size, "dataEngine": "v2",
					"nodeID": node, "diskID": disk, "active": true, "healthyAt": "2026-12-03T14:00:00Z"},
				"status": object{"currentState": "stopped"},
			})
		}
		return replicas, disks
	}
	t.Run("qualified", func(t *testing.T) {
		replicas, disks := makeCopies()
		if !corootApplicationStagedCopies(volume, replicas, disks) {
			t.Fatal("three detached, qualified copies were refused")
		}
	})
	for test, alter := range map[string]func([]object, []cnpgRecoveryDiskBinding){
		"wrong owner": func(r []object, _ []cnpgRecoveryDiskBinding) {
			r[0]["metadata"] = object{}
		},
		"failed copy": func(r []object, _ []cnpgRecoveryDiskBinding) {
			valueObject(r[0], "spec")["failedAt"] = "2026-12-03T14:01:00Z"
		},
		"deleting copy": func(r []object, _ []cnpgRecoveryDiskBinding) {
			valueObject(r[0], "metadata")["deletionTimestamp"] = "2026-12-03T14:01:00Z"
		},
		"size mismatch": func(r []object, _ []cnpgRecoveryDiskBinding) {
			valueObject(r[0], "spec")["volumeSize"] = "5368709120"
		},
		"unqualified disk": func(r []object, _ []cnpgRecoveryDiskBinding) {
			valueObject(r[0], "spec")["diskID"] = "another-disk"
		},
		"two copies on one node": func(r []object, disks []cnpgRecoveryDiskBinding) {
			disks[1].Node = disks[0].Node
			valueObject(r[1], "spec")["nodeID"] = disks[0].Node
		},
	} {
		t.Run(test, func(t *testing.T) {
			replicas, disks := makeCopies()
			alter(replicas, disks)
			if corootApplicationStagedCopies(volume, replicas, disks) {
				t.Fatal("an unsafe detached placement was accepted")
			}
		})
	}
}

func TestCorootApplicationResumeAllowsOnlySourceVersionChanges(t *testing.T) {
	record := corootApplicationStageRecord{Before: corootApplicationSources{
		Members: [2]corootApplicationMember{{Source: providerVolumeClaim{
			ClaimUID: "a0000000-0000-0000-0000-000000000001", PVUID: "a0000000-0000-0000-0000-000000000002",
			ClaimVersion: "11", PVVersion: "12", Handle: "12345",
		}}},
	}}
	current := record.Before
	current.Members[0].Source.ClaimVersion = "40"
	current.Members[0].Source.PVVersion = "41"
	if !record.matchesSourceLineage(current) {
		t.Fatal("metadata-only source versions must not strand the prior reservation")
	}
	for name, replace := range map[string]func(*corootApplicationSources){
		"claim": func(s *corootApplicationSources) {
			s.Members[0].Source.ClaimUID = "a0000000-0000-0000-0000-000000000003"
		},
		"disk": func(s *corootApplicationSources) {
			s.Members[0].Source.Handle = "67890"
		},
		"pod": func(s *corootApplicationSources) {
			s.Members[1].Pod.UID = "a0000000-0000-0000-0000-000000000004"
		},
	} {
		t.Run(name, func(t *testing.T) {
			changed := current
			replace(&changed)
			if record.matchesSourceLineage(changed) {
				t.Fatal("a replacement may not inherit the original reservation")
			}
		})
	}
}

func TestCorootStageAllocationHoldsOnOtherUnfinishedJournal(t *testing.T) {
	const run = "71234567890"
	const source = "c60e4d96307e31ac98acb5c4efaee46df1bcacbf"
	const ns = corootApplicationNamespace
	before := corootApplicationSources{
		Controller: benchmarkResource{Name: corootApplication, Namespace: ns, UID: "a0000000-0000-0000-0000-000000000001"},
		Budget:     benchmarkResource{Name: corootApplication, Namespace: ns, UID: "a0000000-0000-0000-0000-000000000002"},
		Service:    benchmarkResource{Name: corootApplication, Namespace: ns, UID: "a0000000-0000-0000-0000-000000000003"},
		Members:    [2]corootApplicationMember{{Node: benchmarkResource{Name: "prod-worker-1"}}},
	}
	confirmation, err := corootApplicationScope(before)
	if err != nil {
		t.Fatal(err)
	}
	r := corootApplicationStageRecord{
		Run: run, Source: source, AttemptRun: run, AttemptSource: source,
		Phase: "claim-create-requested", Before: before, Confirmation: confirmation,
	}
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	c := client{context: "admin@prod", run: func(_ context.Context, _ []byte, program string, args ...string) ([]byte, error) {
		if program != "kubectl" || !slices.Contains(args, "configmap") || !slices.Contains(args, "--ignore-not-found") {
			t.Fatalf("unexpected stage read: %s %v", program, args)
		}
		if !slices.Contains(args, r.name()) {
			return nil, nil
		}
		return json.Marshal(object{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": object{
				"name": r.name(), "namespace": "longhorn-system", "resourceVersion": "10",
				"uid":         "a0000000-0000-0000-0000-000000000010",
				"annotations": object{corootApplicationCopyOwner: run + ":" + source},
			},
			"data": object{"record": string(raw)},
		})
	}}
	if err := verifyCorootStageAllocation(t.Context(), c, "longhorn-v2-coroot-clickhouse-1"); err == nil {
		t.Fatal("an unfinished application stage did not block a ClickHouse allocation")
	}
	if err := verifyCorootStageAllocation(t.Context(), c, r.name()); err != nil {
		t.Fatal("the own reservation should be eligible to resume:", err)
	}
}

func TestCorootStageDiskContinuityChecksRetainedReserve(t *testing.T) {
	const uid = "a0000000-0000-0000-0000-000000000001"
	disks := []cnpgRecoveryDiskBinding{
		{Node: "worker", NodeUID: uid, DiskUUID: "disk1", InstanceManager: "manager1"},
		{Node: "worker", NodeUID: uid, DiskName: "reserve", DiskUUID: "disk2", InstanceManager: "manager2"},
	}
	c := client{context: "admin@prod", run: func(_ context.Context, _ []byte, program string, args ...string) ([]byte, error) {
		if program != "kubectl" || !slices.Contains(args, "nodes.longhorn.io") {
			t.Fatalf("unexpected disk read: %s %v", program, args)
		}
		return json.Marshal(object{"items": []object{{
			"apiVersion": "longhorn.io/v1beta2", "kind": "Node",
			"metadata": object{"name": "worker", "namespace": "longhorn-system", "uid": uid, "resourceVersion": "12"},
			"status": object{"diskStatus": object{
				"longhorn-v2": object{"diskUUID": "disk1", "instanceManagerName": "manager1"},
				"reserve":     object{"diskUUID": "disk2", "instanceManagerName": "manager2"},
			}},
		}}})
	}}
	if err := verifyCorootStageDisks(t.Context(), c, disks); err != nil {
		t.Fatal("the captured primary and reserve identities failed readback:", err)
	}
	for _, field := range []string{"disk UUID", "instance manager"} {
		t.Run(field, func(t *testing.T) {
			changed := slices.Clone(disks)
			if field == "disk UUID" {
				changed[1].DiskUUID = "previous-disk"
			} else {
				changed[1].InstanceManager = "previous-manager"
			}
			if err := verifyCorootStageDisks(t.Context(), c, changed); err == nil {
				t.Fatal("a changed reserve disk was accepted")
			}
		})
	}
}
