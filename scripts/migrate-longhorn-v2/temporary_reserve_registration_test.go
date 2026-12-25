package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestRetainedReserveRegistrationIsAdditiveAndFenced(t *testing.T) {
	storage := object{
		"metadata": object{"uid": "worker-storage", "resourceVersion": "11", "annotations": object{temporaryActivationOwner: "activation"}},
		"spec":     object{"disks": blockDisksFor(temporaryRawID(temporaryReserveSelection))},
	}
	changes := retainedReserveRegistrationChanges(storage, "reserve-journal")
	if len(changes) != 2 ||
		text(changes[0], "op") != "add" || text(changes[0], "path") != "/metadata/annotations/storage.platform.devantler.tech~1longhorn-v2-retained-reserve" ||
		text(changes[0], "value") != "reserve-journal" ||
		text(changes[1], "op") != "add" || text(changes[1], "path") != "/spec/disks/"+temporaryReserveDiskName ||
		value(changes[1], "value", "allowScheduling") != false ||
		text(changes[1], "value", "path") != "/dev/mapper/luks2-r-longhorn" {
		t.Fatalf("reserve registration changed existing storage or enabled placement prior to proof: %#v", changes)
	}
	if _, present := valueObject(storage, "spec", "disks")[temporaryReserveDiskName]; present {
		t.Fatal("composing the mutation altered the observed source")
	}
}

func TestRetainedReserveRegistrationCannotUseReadOnlyConfirmation(t *testing.T) {
	env := dispatchFixture()
	env["LONGHORN_V2_OPERATION"] = temporaryReserveRegistrationOperation
	env["LONGHORN_V2_NODE"] = temporaryReserveSelection
	env["LONGHORN_V2_DATABASE"] = ""
	env["LONGHORN_V2_CONFIRM"] = temporaryReserveObservation + ":" + temporaryReserveSelection
	getenv := func(key string) string { return env[key] }
	if err := authorizeTemporaryReserveRegistration(getenv); err == nil {
		t.Fatal("read-only confirmation authorized storage registration")
	}
	env["LONGHORN_V2_CONFIRM"] = temporaryReserveRegistrationOperation + ":" + temporaryReserveSelection
	if err := authorizeTemporaryReserveRegistration(getenv); err != nil {
		t.Fatal(err)
	}
	env["LONGHORN_V2_NODE"] = "temporary-v1-1"
	if err := authorizeTemporaryReserveRegistration(getenv); err == nil {
		t.Fatal("another host was authorized")
	}
}

func TestPendingRetainedReserveCannotHideAnAssignedReplica(t *testing.T) {
	const name = "autoscale-longhorn-v2-1234567890abcdef"
	const uid = "longhorn-worker-uid"
	const manager = "instance-manager-v2"
	planned := temporaryReserveRegistration{ActivationUID: "activation-journal", Disk: cnpgRecoveryDiskBinding{
		Selection: temporaryReserveSelection, Node: name, NodeUID: uid, DiskName: temporaryReserveDiskName, InstanceManager: manager,
	}}
	diskSpec := blockDisksFor(temporaryRawID(temporaryReserveSelection))
	diskSpec[temporaryReserveDiskName] = retainedReserveDiskSpec(false)
	worker := object{
		"metadata": object{"name": name, "uid": uid, "annotations": object{temporaryReserveOwner: "reserve-journal", temporaryActivationOwner: "activation-journal"}},
		"spec":     object{"disks": diskSpec},
		"status": object{"diskStatus": object{
			"longhorn-v2":            object{"instanceManagerName": manager},
			temporaryReserveDiskName: object{"diskUUID": "retained-disk-uuid"},
		}},
	}
	receipt := object{"metadata": object{"uid": "reserve-journal"}}
	foreignOwner := planned
	foreignOwner.ActivationUID = "another-activation"
	mismatched := inventory{storageNodes: []object{worker}}
	if _, err := projectReserveRegistration(&mismatched, receipt, foreignOwner); err == nil {
		t.Fatal("registration continued under a different activation")
	}
	occupied := inventory{storageNodes: []object{worker}, replicas: []object{
		{"spec": object{"nodeID": name, "diskID": "retained-disk-uuid"}},
	}}
	if _, err := projectReserveRegistration(&occupied, receipt, planned); err == nil {
		t.Fatal("a Replica already assigned to the pending disk was hidden")
	}
	sealed := planned
	sealed.Disk.DiskUUID = "retained-disk-uuid"
	receipt["immutable"] = true
	if _, err := projectReserveRegistration(&occupied, receipt, sealed); err != nil ||
		occupied.reserve == nil || *occupied.reserve != sealed.Disk ||
		value(occupied.storageNodes[0], "spec", "disks", temporaryReserveDiskName, "allowScheduling") != false {
		t.Fatalf("the sealed disabled disk and its retained replica were omitted: %v", err)
	}
	delete(receipt, "immutable")
	empty := inventory{storageNodes: []object{worker}}
	if _, err := projectReserveRegistration(&empty, receipt, planned); err != nil {
		t.Fatal(err)
	}
	if value(empty.storageNodes[0], "spec", "disks", temporaryReserveDiskName) != nil ||
		value(worker, "spec", "disks", temporaryReserveDiskName) == nil {
		t.Fatal("the pending disk was not isolated from the original scheduler read")
	}
}

func TestDisabledReserveRequiresExactRetainedReplicaLedger(t *testing.T) {
	binding := cnpgRecoveryDiskBinding{Selection: temporaryReserveSelection, DiskName: temporaryReserveDiskName, Node: "qualified-worker", DiskUUID: "verified-disk"}
	const path = "/dev/mapper/luks2-r-longhorn"
	status := object{"diskPath": path, "storageMaximum": float64(96 * recoveryGiB),
		"storageScheduled": float64(recoveryGiB), "scheduledReplica": object{"retained-replica": float64(recoveryGiB)}}
	replica := object{"apiVersion": "longhorn.io/v1beta2", "kind": "Replica",
		"metadata": object{"name": "retained-replica", "namespace": "longhorn-system",
			"uid": "12345678-1234-4234-8234-000000000001", "resourceVersion": "1"},
		"spec": object{"nodeID": binding.Node, "diskID": binding.DiskUUID, "diskPath": path,
			"dataEngine": "v2", "volumeSize": "1073741824"}}
	if !disabledAdditionalDiskReplicasMatch(binding, status, []object{replica}) {
		t.Fatal("the retained replica was not verified")
	}
	if disabledAdditionalDiskReplicasMatch(binding, status, nil) || disabledAdditionalDiskReplicasMatch(binding, status, []object{replica, replica}) {
		t.Fatal("a missing or duplicate replica satisfied the ledger")
	}
	for key, wrong := range map[string]string{"nodeID": "other-worker", "diskID": "other-disk",
		"diskPath": "/dev/other", "dataEngine": "v1", "volumeSize": "2147483648"} {
		spec := valueObject(replica, "spec")
		original := spec[key]
		spec[key] = wrong
		if disabledAdditionalDiskReplicasMatch(binding, status, []object{replica}) {
			t.Fatalf("a replica contradicting the sealed device was counted despite changed %s", key)
		}
		spec[key] = original
	}
}

func TestUnverifiedReserveEnableDisablesOnlyItsOwnDisk(t *testing.T) {
	const node = "autoscale-longhorn-v2-1234567890abcdef"
	const namespace = "longhorn-system"
	const uid = "12345678-1234-4234-8234-000000000001"
	const activation = "12345678-1234-4234-8234-000000000002"
	const preparation = "12345678-1234-4234-8234-000000000003"
	const destination = "12345678-1234-4234-8234-000000000004"
	const owner = "12345678-1234-4234-8234-000000000005"
	source := strings.Repeat("c", 40)
	record := temporaryReserveRegistration{Version: 1, Source: source, Run: "101", ActivationUID: activation, PreparationUID: preparation,
		Disk: cnpgRecoveryDiskBinding{Node: node, NodeUID: uid, DiskName: temporaryReserveDiskName, Selection: temporaryReserveSelection,
			DiskUUID: destination, InstanceManager: "instance-manager-v2"}}
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	receipt := object{"apiVersion": "v1", "kind": "ConfigMap", "immutable": true, "data": object{"record": string(raw)},
		"metadata": object{"namespace": namespace, "name": temporaryReserveJournal, "uid": owner, "resourceVersion": "2"}}
	for _, state := range []string{"enabled", "main moved after enable", "main moved, foreign owner", "main moved, replaced receipt", "already disabled", "foreign activation"} {
		t.Run(state, func(t *testing.T) {
			disk := retainedReserveDiskSpec(state != "already disabled")
			registered := activation
			if state == "foreign activation" {
				registered = preparation
			}
			storage := object{"apiVersion": "longhorn.io/v1beta2", "kind": "Node",
				"metadata": object{"namespace": namespace, "uid": uid, "name": node, "resourceVersion": "43",
					"annotations": object{temporaryActivationOwner: registered, temporaryReserveOwner: owner}},
				"spec": object{"disks": object{temporaryReserveDiskName: disk}}}
			if state == "main moved, foreign owner" {
				valueObject(storage, "metadata", "annotations")[temporaryReserveOwner] = preparation
			}
			liveReceipt := receipt
			if state == "main moved, replaced receipt" {
				liveReceipt = object{"apiVersion": "v1", "kind": "ConfigMap", "immutable": true, "data": receipt["data"],
					"metadata": object{"namespace": namespace, "name": temporaryReserveJournal, "uid": destination, "resourceVersion": "2"}}
			}
			writes := 0
			runner := func(ctx context.Context, body []byte, program string, args ...string) ([]byte, error) {
				if ctx.Err() != nil {
					t.Fatal("the cancelled enable context was reused for rollback")
				}
				switch program {
				case "git":
					current := source
					if strings.HasPrefix(state, "main moved") {
						current = strings.Repeat("d", 40)
					}
					return []byte(current + "\trefs/heads/main\n"), nil
				case "kubectl":
					if len(args) < 5 || !slices.Equal(args[:2], []string{"--context=admin@prod", "--request-timeout=20s"}) {
						t.Fatalf("unbound reserve command %v", args)
					}
					switch {
					case slices.Equal(args[2:5], []string{"get", "configmap", temporaryReserveJournal}):
						return json.Marshal(liveReceipt)
					case slices.Equal(args[2:5], []string{"get", "nodes.longhorn.io", node}):
						return json.Marshal(storage)
					case slices.Equal(args[2:5], []string{"patch", "nodes.longhorn.io", node}):
						writes++
						var patch []object
						path := "/spec/disks/" + temporaryReserveDiskName + "/allowScheduling"
						if err := json.Unmarshal(body, &patch); err != nil || len(patch) != 4 ||
							text(patch[0], "value") != uid || text(patch[1], "value") != "43" ||
							text(patch[2], "op") != "test" || text(patch[2], "path") != path || value(patch[2], "value") != true ||
							text(patch[3], "op") != "replace" || text(patch[3], "path") != path || value(patch[3], "value") != false {
							t.Fatal("reserve rollback extended beyond the exact scheduling flag or lacked preconditions")
						}
						disk["allowScheduling"] = false
						return nil, nil
					}
				}
				t.Fatalf("unexpected command %s %v", program, args)
				return nil, nil
			}
			a := temporaryV2Activation{c: client{context: "admin@prod", run: runner}, source: source, owner: "101"}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			cause := errors.New("native boot readback failed")
			err := a.disableUnprovenReserve(ctx, receipt, record, cause)
			if !errors.Is(err, cause) {
				t.Fatalf("rollback lost the original failure: %v", err)
			}
			reverts := state == "enabled" || state == "main moved after enable"
			if reverts && (writes != 1 || disk["allowScheduling"] != false) {
				t.Fatal("the uncertain scheduling enable was not reverted")
			}
			outcome := "the reserve scheduling rollback is unverified"
			if reverts || state == "already disabled" {
				outcome = "reserve scheduling is disabled"
			}
			if !strings.Contains(err.Error(), outcome) {
				t.Fatalf("rollback reported an outcome it did not prove: %v", err)
			}
			if !reverts && writes != 0 {
				t.Fatal("an unnecessary or unowned scheduling write was submitted")
			}
		})
	}
}

func TestDisabledReserveUsesLonghornDiskPressureReadback(t *testing.T) {
	const manager = "instance-manager-v2"
	const uuid = "12345678-1234-4234-8234-000000000009"
	// Longhorn 1.13 calculates the Schedulable status from disk pressure.
	// The separate spec flag is what stops scheduling before registration.
	disk := object{
		"diskUUID": uuid, "instanceManagerName": manager, "diskPath": "/dev/mapper/luks2-r-longhorn",
		"diskType": "block", "diskDriver": "aio",
		"storageMaximum": float64(96 * recoveryGiB), "storageAvailable": float64(95 * recoveryGiB),
		"storageScheduled": float64(0), "scheduledReplica": object{}, "scheduledBackingImage": object{},
		"conditions": []any{object{"type": "Ready", "status": "True"}, object{"type": "Schedulable", "status": "True"}},
	}
	worker := object{"status": object{"diskStatus": object{temporaryReserveDiskName: disk}}}
	planned := cnpgRecoveryDiskBinding{InstanceManager: manager}
	bound, err := inactiveReserveDisk(worker, planned)
	if err != nil || bound.DiskUUID != uuid {
		t.Fatalf("Longhorn's healthy disabled disk did not qualify: %v", err)
	}
	disk["scheduledReplica"] = object{"existing-replica": float64(recoveryGiB)}
	if _, err := inactiveReserveDisk(worker, planned); err == nil {
		t.Fatal("a populated scheduling ledger was accepted as unused")
	}
	planned.DiskUUID = uuid
	disk["storageScheduled"] = float64(recoveryGiB)
	disk["storageAvailable"] = float64(85 * recoveryGiB)
	if resumed, err := inactiveReserveDisk(worker, planned); err != nil || resumed != planned {
		t.Fatalf("an already bound reserve with retained replicas could not resume: %v", err)
	}
}

// Every operation shares this classification, so one table covers the states
// that separate call sites used to decide for themselves.
func TestReserveStateHasOneClassification(t *testing.T) {
	const node = "autoscale-longhorn-v2-1234567890abcdef"
	record := func(sealed bool) temporaryReserveRegistration {
		disk := cnpgRecoveryDiskBinding{Node: node, NodeUID: "worker"}
		if sealed {
			disk.DiskUUID = "reserve"
		}
		return temporaryReserveRegistration{ActivationUID: "activation", Disk: disk}
	}
	worker := func(flag any) object {
		w := object{"metadata": object{"name": node, "uid": "worker", "annotations": object{temporaryActivationOwner: "activation"}},
			"spec": object{"disks": object{}}, "status": object{"diskStatus": object{}}}
		if enabled, ok := flag.(bool); ok {
			valueObject(w, "spec", "disks")[temporaryReserveDiskName] = retainedReserveDiskSpec(enabled)
			valueObject(w, "metadata", "annotations")[temporaryReserveOwner] = "receipt"
		}
		return w
	}
	unchanged := func(object) {}
	for name, tc := range map[string]struct {
		flag      any
		sealed    bool
		immutable bool
		change    func(object)
		want      reserveState
	}{
		"absent":                     {nil, false, false, unchanged, reserveAbsent},
		"pending":                    {false, false, false, unchanged, reservePending},
		"held":                       {false, true, true, unchanged, reserveHeld},
		"enabled":                    {true, true, true, unchanged, reserveEnabled},
		"enabled before seal":        {true, false, false, unchanged, reserveUnproven},
		"sealed but missing":         {nil, true, true, unchanged, reserveUnproven},
		"identity without seal":      {false, true, false, unchanged, reserveUnproven},
		"seal without identity":      {false, false, true, unchanged, reserveUnproven},
		"another worker":             {true, true, true, func(w object) { valueObject(w, "metadata")["uid"] = "other" }, reserveUnproven},
		"worker being deleted":       {true, true, true, func(w object) { valueObject(w, "metadata")["deletionTimestamp"] = "now" }, reserveUnproven},
		"another activation":         {true, true, true, func(w object) { valueObject(w, "metadata", "annotations")[temporaryActivationOwner] = "other" }, reserveUnproven},
		"another receipt":            {true, true, true, func(w object) { valueObject(w, "metadata", "annotations")[temporaryReserveOwner] = "other" }, reserveUnproven},
		"ownerless disk":             {true, true, true, func(w object) { delete(valueObject(w, "metadata", "annotations"), temporaryReserveOwner) }, reserveUnproven},
		"leftover owner":             {nil, false, false, func(w object) { valueObject(w, "metadata", "annotations")[temporaryReserveOwner] = "receipt" }, reserveUnproven},
		"leftover status":            {nil, false, false, func(w object) { valueObject(w, "status", "diskStatus")[temporaryReserveDiskName] = object{} }, reserveUnproven},
		"changed disk specification": {true, true, true, func(w object) { valueObject(w, "spec", "disks", temporaryReserveDiskName)["path"] = "/dev/other" }, reserveUnproven},
		"pressure is not a state": {true, true, true, func(w object) {
			valueObject(w, "status", "diskStatus")[temporaryReserveDiskName] = object{"conditions": []any{
				object{"type": "Schedulable", "status": "False", "reason": "DiskPressure"}}}
		}, reserveEnabled},
	} {
		t.Run(name, func(t *testing.T) {
			w := worker(tc.flag)
			tc.change(w)
			receipt := object{"metadata": object{"uid": "receipt"}}
			if tc.immutable {
				receipt["immutable"] = true
			}
			if got := classifyReserve(w, receipt, record(tc.sealed)); got != tc.want {
				t.Fatalf("state %d, want %d", got, tc.want)
			}
		})
	}
}

// Enabling the reserve under an unfinished recovery would let Longhorn place a
// copy on a disk that recovery can never accept.
func TestReserveChangeWaitsForUnfinishedArchives(t *testing.T) {
	f := newRecoveredStorageFixture(t)
	bound := f.p.record
	reserve := cnpgRecoveryDiskBinding{Selection: temporaryReserveSelection, Node: "worker", NodeUID: "worker-uid",
		DiskUUID: "reserve", InstanceManager: "manager", DiskName: temporaryReserveDiskName}
	for name, tc := range map[string]struct {
		change           func(*cnpgProofRecord)
		corrupt, allowed bool
	}{
		"bound to the original disks": {change: func(*cnpgProofRecord) {}},
		"not yet bound":               {change: func(r *cnpgProofRecord) { r.Storage = nil }, allowed: true},
		"already bound to the reserve": {change: func(r *cnpgProofRecord) {
			storage := *r.Storage
			storage.Disks = append(slices.Clone(storage.Disks), reserve)
			r.Storage = &storage
		}, allowed: true},
		"bound to a different reserve": {change: func(r *cnpgProofRecord) {
			storage, other := *r.Storage, reserve
			other.DiskUUID = "replaced"
			storage.Disks = append(slices.Clone(storage.Disks), other)
			r.Storage = &storage
		}},
		"verified and retired": {change: func(r *cnpgProofRecord) {
			*r = recoveredArchiveReceiptFixture(t)
			r.Phase = cnpgArchiveCredentialRetired
		}, allowed: true},
		"cleaned up":            {change: func(r *cnpgProofRecord) { r.Cleaned = true }, allowed: true},
		"retired without proof": {change: func(r *cnpgProofRecord) { r.Phase = cnpgArchiveCredentialRetired }},
		"unreadable journal":    {change: func(r *cnpgProofRecord) { r.Cleaned = true }, corrupt: true},
	} {
		t.Run(name, func(t *testing.T) {
			record := bound
			tc.change(&record)
			cm := ownedCNPGJournalFixture(t, record)
			body, err := json.Marshal(record)
			if err != nil {
				t.Fatal(err)
			}
			if tc.corrupt {
				body = append(body, '{')
			}
			cm["data"] = object{"record": string(body)}
			a := temporaryV2Activation{c: client{context: "admin@prod", run: func(_ context.Context, _ []byte, program string, args ...string) ([]byte, error) {
				if program != "kubectl" || len(args) < 5 || !slices.Equal(args[2:4], []string{"get", "configmap"}) {
					t.Fatalf("unexpected command %s %v", program, args)
				}
				if args[4] != "longhorn-v2-db-proof-"+record.Target {
					return nil, nil
				}
				return json.Marshal(cm)
			}}}
			if err := a.requireSettledArchives(t.Context(), reserve); (err == nil) != tc.allowed {
				t.Fatalf("allowed=%t: %v", tc.allowed, err)
			}
			gate := a.requireReserveChange(t.Context(), object{}, temporaryReserveRegistration{Disk: reserve})
			if !tc.allowed && fmt.Sprint(gate) != fmt.Sprint(a.requireSettledArchives(t.Context(), reserve)) {
				t.Fatalf("a reserve change was not held by the unfinished recovery: %v", gate)
			}
		})
	}
}
