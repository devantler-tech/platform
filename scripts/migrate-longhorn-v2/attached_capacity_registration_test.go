package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestAttachedRecoveryDiskUsesTheRecordedReplacementSlot(t *testing.T) {
	const selection = "temporary-v1-1"
	const activationUID = "8f83a4ea-349f-4968-8da8-ff1a333d4267"
	const receiptUID = "cb077216-6a43-4af6-b9cd-909bce2446d9"
	const storageUID = "4f0e9a1f-aa49-43da-8a90-1096d85b4233"
	const manager = "replacement-manager"
	record := recordedReplacementFixture()
	binding := record.Targets[selection]
	binding.LonghornUID = storageUID
	record.Targets[selection] = binding
	kube := replacementKube{}
	kube.activation(t, record)
	valueObject(kube["configmap/"+temporaryActivationJournal], "metadata")["uid"] = activationUID
	name := attachedRegistrationName(selection)
	raw, err := json.Marshal(attachedRegistration{
		Version: 1, Run: "500", Source: strings.Repeat("a", 40), ActivationUID: activationUID,
		PreparationUID: receiptUID, PreparationDigest: strings.Repeat("b", 64),
		PartitionUUID: "c3459fa4-caa0-487d-bd01-aa5f956a685c",
		Disk: cnpgRecoveryDiskBinding{Selection: selection, Node: binding.Name, NodeUID: storageUID,
			DiskName: temporaryAttachedDiskName, InstanceManager: manager},
	})
	if err != nil {
		t.Fatal(err)
	}
	kube["configmap/"+name] = object{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": object{"name": name, "namespace": "longhorn-system", "uid": receiptUID, "resourceVersion": "1"},
		"data":     object{"record": string(raw)}}
	pools, err := configuredMigrationPools(poolConfigFixture())
	if err != nil {
		t.Fatal(err)
	}
	var s inventory
	for _, worker := range record.Targets {
		parts := strings.Split(worker.Name, "-")
		node := migrationNodeFixture(parts[2], parts[3])
		valueObject(node, "metadata")["uid"] = worker.NodeUID
		valueObject(node, "spec")["providerID"] = worker.ProviderID
		valueObject(node, "status", "nodeInfo")["systemUUID"] = worker.MachineUUID
		valueObject(node, "status", "nodeInfo")["bootID"] = worker.BootID
		s.nodes = append(s.nodes, node)
	}
	s.storageNodes = []object{{"apiVersion": "longhorn.io/v1beta2", "kind": "Node",
		"metadata": object{"name": binding.Name, "uid": storageUID, "namespace": "longhorn-system", "resourceVersion": "1",
			"annotations": object{temporaryActivationOwner: activationUID, attachedRegistrationOwner: receiptUID}},
		"spec":   object{"disks": object{temporaryAttachedDiskName: attachedRegistrationDiskSpec(false)}},
		"status": object{"diskStatus": object{"longhorn-v2": object{"instanceManagerName": manager}}}}}
	original := s.storageNodes[0]
	c := client{context: "fixture", run: kube.run}
	if err := observedAttachedRecoveryDisks(t.Context(), c, &s, pools); err != nil {
		t.Fatalf("the replacement's own receipt must qualify its disabled disk: %v", err)
	}
	if value(s.storageNodes[0], "spec", "disks", temporaryAttachedDiskName) != nil {
		t.Fatal("the disabled pending disk was counted as active recovery storage")
	}
	t.Run("a different activation cannot qualify the disk", func(t *testing.T) {
		valueObject(kube["configmap/"+temporaryActivationJournal], "metadata")["uid"] = "ecb22c50-e9d1-4460-9898-c4c756be70d7"
		s.storageNodes[0] = original
		if err := observedAttachedRecoveryDisks(t.Context(), c, &s, pools); err == nil {
			t.Fatal("a different activation qualified the replacement's pending disk")
		}
		if value(s.storageNodes[0], "spec", "disks", temporaryAttachedDiskName) == nil {
			t.Fatal("a refused pending disk was silently removed from the observation")
		}
	})
}

func TestAttachedRegistrationRequiresTheCompletedPreparationHandoff(t *testing.T) {
	source, digest := strings.Repeat("a", 40), strings.Repeat("b", 64)
	env := map[string]string{
		"GITHUB_ACTIONS": "true", "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REF": "refs/heads/main",
		"GITHUB_REPOSITORY": "devantler-tech/platform", "GITHUB_RUN_ATTEMPT": "1", "RUNNER_ENVIRONMENT": "github-hosted",
		"GITHUB_WORKFLOW_REF": "devantler-tech/platform/.github/workflows/prepare-longhorn-v2-node.yaml@refs/heads/main",
		"GITHUB_SHA":          strings.Repeat("c", 40), "GITHUB_RUN_ID": "500", "GITHUB_ACTOR": "devantler",
		"LONGHORN_V2_OPERATION": registerAttachedV2Capacity, "LONGHORN_V2_NODE": "temporary-v1-1",
		"LONGHORN_V2_CONFIRM": "register-attached-v2-capacity:temporary-v1-1:123:" + source + ":" + digest,
	}
	get := func(key string) string { return env[key] }
	input, err := authorizeAttachedRegistration(get)
	if err != nil || input != (attachedRegistrationInput{Run: "123", Source: source, Digest: digest}) {
		t.Fatal("the preparation handoff did not authorize enrollment", err)
	}
	for field, wrong := range map[string]string{
		"GITHUB_RUN_ATTEMPT": "2", "GITHUB_RUN_ID": "123", "GITHUB_ACTOR": "botantler-1[bot]",
		"LONGHORN_V2_NODE": "temporary-v1-2", "LONGHORN_V2_CONFIRM": strings.ReplaceAll(env["LONGHORN_V2_CONFIRM"], digest, "invalid"),
	} {
		original := env[field]
		env[field] = wrong
		if _, err := authorizeAttachedRegistration(get); err == nil {
			t.Fatalf("the registration accepted a changed %s", field)
		}
		env[field] = original
	}
	t.Run("enable consumes the separate protected registration", func(t *testing.T) {
		env["LONGHORN_V2_OPERATION"] = enableAttachedV2Capacity
		env["LONGHORN_V2_CONFIRM"] = "enable-attached-v2-capacity:temporary-v1-1:123:" + source
		run, revision, err := authorizeAttachedScheduling(get, enableAttachedV2Capacity)
		if err != nil || run != "123" || revision != source {
			t.Fatal("the exact registration did not authorize scheduling", err)
		}
		env["LONGHORN_V2_CONFIRM"] += ":" + digest
		if _, _, err := authorizeAttachedScheduling(get, enableAttachedV2Capacity); err == nil {
			t.Fatal("the scheduling step accepted preparation confirmation syntax")
		}
	})
	t.Run("withdrawal requires separate confirmation", func(t *testing.T) {
		env["LONGHORN_V2_OPERATION"] = withdrawAttachedV2Capacity
		env["LONGHORN_V2_CONFIRM"] = "enable-attached-v2-capacity:temporary-v1-1:123:" + source
		if _, _, err := authorizeAttachedScheduling(get, withdrawAttachedV2Capacity); err == nil {
			t.Fatal("an enable confirmation authorized withdrawal")
		}
		env["LONGHORN_V2_CONFIRM"] = "withdraw-attached-v2-capacity:temporary-v1-1:123:" + source
		run, revision, err := authorizeAttachedScheduling(get, withdrawAttachedV2Capacity)
		if err != nil || run != "123" || revision != source {
			t.Fatal("the exact registration did not authorize withdrawal", err)
		}
	})
}

func TestAttachedSchedulingRollbackOnlyClosesTheOwningRunsDisk(t *testing.T) {
	const ourRun, otherRun = "123:our-source", "456:other-source"
	cause := errors.New("the current recovery placement changed")
	for _, owner := range []string{ourRun, otherRun} {
		t.Run(owner, func(t *testing.T) {
			writes := 0
			state := reserveEnabled
			node := object{"metadata": object{"name": "worker", "uid": "the-worker-uid", "resourceVersion": "41",
				"annotations": object{attachedSchedulingOwner: owner}}}
			a := temporaryV2Activation{c: client{context: "admin@prod",
				run: func(ctx context.Context, payload []byte, program string, args ...string) ([]byte, error) {
					if ctx.Err() != nil || program != "kubectl" || len(args) < 6 ||
						args[2] != "patch" || args[3] != "nodes.longhorn.io" || args[4] != "worker" {
						t.Fatal("rollback escaped the selected Longhorn node")
					}
					var operations []object
					if json.Unmarshal(payload, &operations) != nil || len(operations) != 5 ||
						text(operations[2], "path") != "/metadata/annotations/storage.platform.devantler.tech~1longhorn-v2-attached-scheduling" ||
						text(operations[2], "value") != ourRun || text(operations[4], "path") != "/spec/disks/longhorn-v2-attached/allowScheduling" ||
						value(operations[4], "value") != false {
						t.Fatal("rollback lost the owning run or precise scheduling change")
					}
					writes++
					state = reserveHeld
					return nil, nil
				}}}
			ctx, stop := context.WithCancel(t.Context())
			stop()
			err := a.rollbackAttachedScheduling(ctx, func(context.Context) (object, reserveState, error) {
				return node, state, nil
			}, ourRun, cause)
			if !errors.Is(err, cause) {
				t.Fatal("rollback lost the original hold reason")
			}
			if owner == ourRun && (writes != 1 || state != reserveHeld) {
				t.Fatal("the owning run's scheduling flag remained open")
			}
			if owner == otherRun && (writes != 0 || state != reserveEnabled || !errors.Is(err, errReadinessTerminal)) {
				t.Fatal("rollback touched another run's scheduling flag")
			}
		})
	}
}

func TestAttachedSchedulingRequiresVerificationOutsideTheOwningProbe(t *testing.T) {
	const node = "autoscale-longhorn-v1-f00000000000004"
	source := strings.Repeat("a", 40)
	pending := "pending:123:" + source
	probe := attachedSchedulingProbe{node: node, pending: pending}
	for _, trial := range []struct {
		name, marker string
		runtime, own bool
	}{
		{node, pending, false, true},
		{"autoscale-longhorn-v1-f00000000000005", pending, false, false},
		{node, "pending:456:" + source, false, false},
		{node, "123:" + source, false, false},
		{node, "verified:0:" + source, false, false},
		{node, "verified:123:" + source, true, true},
	} {
		storage := object{"metadata": object{"name": trial.name, "annotations": object{attachedSchedulingOwner: trial.marker}}}
		if got := (attachedSchedulingProbe{}).accepts(storage); got != trial.runtime {
			t.Errorf("runtime accepted %q on %q = %t", trial.marker, trial.name, got)
		}
		if got := probe.accepts(storage); got != trial.own {
			t.Errorf("own probe accepted %q on %q = %t", trial.marker, trial.name, got)
		}
	}
}

func TestAttachedRegistrationSealsOnlyTheExpectedEmptyDisabledDisk(t *testing.T) {
	const uid, diskUUID = "8f83a4ea-349f-4968-8da8-ff1a333d4267", "cb077216-6a43-4af6-b9cd-909bce2446d9"
	const node = "autoscale-longhorn-v1-r1"
	b := cnpgRecoveryDiskBinding{Selection: "temporary-v1-1", Node: node, NodeUID: uid, DiskName: temporaryAttachedDiskName, InstanceManager: "pinned-manager"}
	record := attachedRegistration{ActivationUID: uid, Disk: b}
	receipt := object{"metadata": object{"uid": diskUUID}}
	diskSpec := attachedRegistrationDiskSpec(false)
	status := object{"diskUUID": diskUUID, "diskPath": "/dev/mapper/luks2-r-longhorn-attached",
		"diskType": "block", "diskDriver": "aio", "instanceManagerName": b.InstanceManager,
		"storageMaximum": float64(58122 * (recoveryGiB / 1024)), "storageAvailable": float64(58122 * (recoveryGiB / 1024)),
		"storageScheduled": float64(0), "scheduledReplica": object{},
		"conditions": []any{object{"type": "Ready", "status": "True"}, object{"type": "Schedulable", "status": "True"}}}
	annotations := object{temporaryActivationOwner: uid, attachedRegistrationOwner: diskUUID}
	worker := object{"apiVersion": "longhorn.io/v1beta2", "kind": "Node",
		"metadata": object{"name": node, "namespace": "longhorn-system", "uid": uid, "resourceVersion": "1", "annotations": annotations},
		"spec":     object{"disks": object{temporaryAttachedDiskName: diskSpec}},
		"status":   object{"diskStatus": object{temporaryAttachedDiskName: status, "longhorn-v2": object{"instanceManagerName": b.InstanceManager}}}}
	if classifyAttachedRegistration(worker, receipt, record) != reservePending {
		t.Fatal("the owned disabled disk did not reach pending registration")
	}
	verify := func() (cnpgRecoveryDiskBinding, error) {
		return readAttachedRegistrationDisk(worker, b)
	}
	// This is the usable size measured on a nearly full 56 GiB raw partition.
	// It admitted an empty stage but exhausted the copy margin after ext4 initialization.
	previousSize := float64(57102 * (recoveryGiB / 1024))
	maximum, available := status["storageMaximum"], status["storageAvailable"]
	status["storageMaximum"], status["storageAvailable"] = previousSize, previousSize
	if _, err := verify(); err == nil {
		t.Fatal("registration accepted the disk that exhausted the ClickHouse copy margin")
	}
	status["storageMaximum"], status["storageAvailable"] = maximum, available
	status["storageAvailable"] = float64(55 * recoveryGiB)
	if _, err := verify(); err == nil {
		t.Fatal("registration accepted a disk without enough free space for initialization and copy")
	}
	status["storageAvailable"] = available
	bound, err := verify()
	if err != nil || bound.DiskUUID != diskUUID {
		t.Fatal("the exact empty disk failed qualification", err)
	}
	diskSpec["allowScheduling"] = true
	if classifyAttachedRegistration(worker, receipt, record) != reserveUnproven {
		t.Fatal("an unsealed disk was allowed to schedule")
	}
	diskSpec["allowScheduling"] = false
	for field, changed := range map[string]any{
		"diskPath": "/dev/mapper/luks2-r-longhorn", "instanceManagerName": "another-manager",
		"storageMaximum": float64(53 * recoveryGiB), "scheduledReplica": object{"unexpected": float64(recoveryGiB)},
	} {
		original := status[field]
		status[field] = changed
		if _, err := verify(); err == nil {
			t.Fatalf("an empty-disk readback accepted a changed %s", field)
		}
		status[field] = original
	}
	receipt["immutable"], record.Disk = true, bound
	if classifyAttachedRegistration(worker, receipt, record) != reserveHeld {
		t.Fatal("the sealed disk was not held closed")
	}
	annotations[attachedRegistrationOwner] = uid
	if classifyAttachedRegistration(worker, receipt, record) != reserveUnproven {
		t.Fatal("a replaced registration owner was accepted")
	}
}

// Longhorn moves a disk's free space about once a minute. That must not refuse
// the step, but the later capacity check must see the new number.
func TestAttachedSchedulingAcceptsOnlyAMovedFreeSpace(t *testing.T) {
	worker := func() object {
		return object{"metadata": object{"name": "worker", "uid": "the-worker-uid", "resourceVersion": "1"},
			"spec": object{"allowScheduling": true, "disks": object{"longhorn-v2": object{"allowScheduling": true}}},
			"status": object{"conditions": []any{object{"type": "Ready", "status": "True"}},
				"diskStatus": object{"longhorn-v2": object{"diskUUID": "disk", "storageAvailable": float64(40), "storageScheduled": float64(9),
					"healthDataLastCollectedAt": "2026-01-01T00:00:00Z"}}}}
	}
	checked := inventory{storageNodes: []object{{"metadata": object{"name": "other"}}, worker()}}
	disk := func(o object) object { return valueObject(o, "status", "diskStatus", "longhorn-v2") }

	moved := worker()
	valueObject(moved, "metadata")["resourceVersion"] = "2"
	disk(moved)["storageAvailable"], disk(moved)["healthDataLastCollectedAt"] = float64(3), "2026-01-01T00:10:00Z"
	got, err := withCurrentStorageNode(checked, moved)
	if err != nil || value(disk(got.storageNodes[1]), "storageAvailable") != float64(3) ||
		text(got.storageNodes[1], "metadata", "resourceVersion") != "2" {
		t.Fatalf("a moved free space was refused or hidden: %v", err)
	}
	if value(disk(checked.storageNodes[1]), "storageAvailable") != float64(40) || value(disk(moved), "storageAvailable") != float64(3) {
		t.Fatal("the comparison changed one of the two reads")
	}
	for name, change := range map[string]func(object){
		"another worker":   func(o object) { valueObject(o, "metadata")["name"] = "unknown" },
		"no name":          func(o object) { delete(valueObject(o, "metadata"), "name") },
		"replaced worker":  func(o object) { valueObject(o, "metadata")["uid"] = "another-uid" },
		"changed settings": func(o object) { valueObject(o, "spec")["evictionRequested"] = true },
		"new assignment":   func(o object) { disk(o)["storageScheduled"] = float64(10) },
		"replaced disk":    func(o object) { disk(o)["diskUUID"] = "another-disk" },
		"additional disk":  func(o object) { valueObject(o, "status", "diskStatus")["new"] = object{"storageAvailable": float64(1)} },
		"unhealthy worker": func(o object) {
			valueObject(o, "status")["conditions"] = []any{object{"type": "Ready", "status": "False"}}
		},
		"missing free space and disk": func(o object) { delete(valueObject(o, "status", "diskStatus"), "longhorn-v2") },
	} {
		changed := worker()
		change(changed)
		if _, err := withCurrentStorageNode(checked, changed); err == nil {
			t.Errorf("accepted: %s", name)
		}
	}
}
