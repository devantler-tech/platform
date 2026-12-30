package main

import (
	"fmt"
	"slices"
	"strconv"
	"testing"
)

func recoveryCapacityFixture() ([]object, []object, []cnpgRecoveryDiskBinding) {
	var nodes, replicas []object
	var bindings []cnpgRecoveryDiskBinding
	for i, selection := range temporaryV2Selections {
		name, uuid, manager := fmt.Sprintf("storage-%d", i), fmt.Sprintf("disk-%d", i), fmt.Sprintf("im-%d", i)
		n := resource(name)
		disks := blockDisksFor(temporaryRawID(selection))
		path := text(disks, "longhorn-v2", "path")
		n["spec"] = object{"disks": disks, "allowScheduling": true, "evictionRequested": false}
		status := object{"diskUUID": uuid, "diskPath": path, "diskType": "block", "diskDriver": "aio", "instanceManagerName": manager,
			"storageMaximum": float64(95 * recoveryGiB), "storageAvailable": float64(70 * recoveryGiB), "storageScheduled": float64(20 * recoveryGiB),
			"scheduledReplica": object{fmt.Sprintf("replica-%d", i): float64(20 * recoveryGiB)}, "scheduledBackingImage": object{},
			"conditions": []any{object{"type": "Ready", "status": "True"}, object{"type": "Schedulable", "status": "True"}}}
		n["status"] = object{"conditions": readyConditions(), "diskStatus": object{"longhorn-v2": status}}
		nodes = append(nodes, n)
		bindings = append(bindings, cnpgRecoveryDiskBinding{Selection: selection, Node: name, NodeUID: text(n, "metadata", "uid"), DiskUUID: uuid, InstanceManager: manager})
		r := resource(fmt.Sprintf("replica-%d", i))
		r["spec"] = object{"dataEngine": "v2", "nodeID": name, "diskID": uuid, "diskPath": path, "volumeSize": "21474836480"}
		replicas = append(replicas, r)
	}
	// Retained V1 filesystem data is not an allocation on the V2 disk UUIDs.
	v1 := resource("retained-v1")
	v1["spec"] = object{"dataEngine": "v1", "diskID": "old-filesystem", "volumeSize": "107374182400"}
	replicas = append(replicas, v1)
	return nodes, replicas, bindings
}

func recoveryDisk(n object) object {
	return value(n, "status", "diskStatus", "longhorn-v2").(object)
}

func TestQualifiedRetainedReservePreservesArchiveDiskBindings(t *testing.T) {
	_, _, bindings := recoveryCapacityFixture()
	archived := cnpgStorageEnvironment{
		Activation: benchmarkResource{Name: temporaryActivationJournal, Namespace: "longhorn-system", UID: "activation"},
		Targets:    make(map[string]temporaryV2Binding),
		Disks:      bindings,
	}
	var extra cnpgRecoveryDiskBinding
	for _, disk := range bindings {
		archived.Targets[disk.Selection] = temporaryV2Binding{Selection: disk.Selection, Name: disk.Node}
		if disk.Selection == temporaryReserveSelection {
			extra = disk
		}
	}
	extra.DiskName, extra.DiskUUID = "longhorn-v2-retained", "retained-disk"
	qualified := archived
	qualified.Disks = append(append([]cnpgRecoveryDiskBinding{}, bindings...), extra)
	if !recoveryStoragePreservesArchive(qualified, archived) || !recoveryStoragePreservesArchive(archived, archived) {
		t.Fatal("the current storage should preserve the original archive bindings")
	}
	if recoveryStoragePreservesArchive(archived, qualified) {
		t.Fatal("the archived reserve disk disappeared")
	}
	for name, mutate := range map[string]func(*cnpgStorageEnvironment){
		"replaced primary disk": func(s *cnpgStorageEnvironment) { s.Disks[0].DiskUUID = "replacement" },
		"duplicate disk UUID":   func(s *cnpgStorageEnvironment) { s.Disks[3].DiskUUID = s.Disks[0].DiskUUID },
		"wrong reserve host":    func(s *cnpgStorageEnvironment) { s.Disks[3].Node = "other-host" },
		"changed activation":    func(s *cnpgStorageEnvironment) { s.Activation.UID = "replacement" },
		"different reserve":     func(s *cnpgStorageEnvironment) { s.Disks[3].DiskName = "different" },
	} {
		t.Run(name, func(t *testing.T) {
			candidate := qualified
			candidate.Disks = append([]cnpgRecoveryDiskBinding{}, qualified.Disks...)
			mutate(&candidate)
			if recoveryStoragePreservesArchive(candidate, archived) {
				t.Fatal("a changed storage identity was treated as continuous")
			}
		})
	}
}

func TestRecoveryCapacityReservesFullDatabaseSizeOnEveryReplicaDisk(t *testing.T) {
	nodes, replicas, bindings := recoveryCapacityFixture()
	if err := verifyRecoveryClaimCapacity("10Gi", nodes, replicas, nil, nil, bindings); err != nil {
		t.Fatal(err)
	}
	// 4 GiB canary space fits here; the actual 10 GiB restore plus reviewed
	// reserves and the strict 25% physical free floor does not.
	recoveryDisk(nodes[2])["storageAvailable"] = float64(39 * recoveryGiB)
	if err := verifyRecoveryClaimCapacity("10Gi", nodes, replicas, nil, nil, bindings); err == nil {
		t.Fatal("one insufficient replica disk accepted for the full database restore")
	}
}

func additionalRecoveryCapacityFixture() ([]object, []object, []cnpgRecoveryDiskBinding) {
	nodes, replicas, primary := recoveryCapacityFixture()
	bindings := slices.Clone(primary)
	for i, disk := range primary {
		recoveryDisk(nodes[i])["storageAvailable"] = float64(30 * recoveryGiB)
		name, rawID, maximum := "longhorn-v2-attached", "r-longhorn-attached", uint64(55)
		if disk.Selection == temporaryReserveSelection {
			name, rawID, maximum = temporaryReserveDiskName, "r-longhorn", 96
		}
		disk.DiskName, disk.DiskUUID = name, "extra-"+disk.DiskUUID
		bindings = append(bindings, disk)
		spec := blockDisksFor(rawID)["longhorn-v2"].(object)
		valueObject(nodes[i], "spec", "disks")[name] = spec
		valueObject(nodes[i], "status", "diskStatus")[name] = object{
			"diskUUID": disk.DiskUUID, "diskPath": text(spec, "path"),
			"diskType": "block", "diskDriver": "aio", "instanceManagerName": disk.InstanceManager,
			"storageMaximum": float64(maximum * recoveryGiB), "storageAvailable": float64(maximum * recoveryGiB),
			"storageScheduled": float64(0), "scheduledReplica": object{}, "scheduledBackingImage": object{},
			"conditions": []any{object{"type": "Ready", "status": "True"}, object{"type": "Schedulable", "status": "True"}},
		}
	}
	return nodes, replicas, bindings
}

func TestRecoveryCapacityCountsAttachedDisksWithinTheOriginalDomains(t *testing.T) {
	nodes, replicas, bindings := additionalRecoveryCapacityFixture()
	check := func(candidate []cnpgRecoveryDiskBinding) error {
		return verifyRecoveryClaimCapacity("35Gi", nodes, replicas, nil, nil, candidate)
	}
	for _, node := range nodes {
		recoveryDisk(node)["storageAvailable"] = float64(62 * recoveryGiB)
	}
	if err := check(bindings); err == nil {
		t.Fatal("an insufficient primary remained a possible scheduler placement")
	}
	for _, node := range nodes {
		primaryDisk := recoveryDisk(node)
		primaryDisk["storageAvailable"] = float64((95 * recoveryGiB) / 4)
		primaryDisk["conditions"] = []any{
			object{"type": "Ready", "status": "True"},
			object{"type": "Schedulable", "status": "False", "reason": "DiskPressure"},
		}
	}
	if err := check(bindings); err != nil {
		t.Fatalf("the three independently qualified, sufficient domains were refused: %v", err)
	}
	if err := check(bindings[:len(bindings)-1]); err == nil {
		t.Fatal("an enrolled disk without a qualified binding was counted")
	}
	changed := slices.Clone(bindings)
	changed[3].Node = bindings[1].Node
	if err := check(changed); err == nil {
		t.Fatal("a disk moved to a different verified node was counted")
	}
	valueObject(nodes[0], "spec", "disks", "longhorn-v2-attached")["allowScheduling"] = false
	if err := check(bindings); err == nil {
		t.Fatal("a disabled attached disk was admitted for a new allocation")
	}
}

// Production's original disks have promised more than their free space, so
// Longhorn scores them as unusable and places a new copy on the other disk of
// that host, even while they stay above the native minimum.
func TestRecoveryCapacityPassesOverADiskLonghornWouldNotChoose(t *testing.T) {
	for name, tc := range map[string]struct {
		change  func(nodes []object)
		accepts bool
	}{
		"every host has a disk Longhorn chooses": {func([]object) {}, true},
		"the original disk is below the 25% floor": {func(n []object) {
			recoveryDisk(n[0])["storageAvailable"] = float64(20 * recoveryGiB)
		}, true},
		"Longhorn could still choose the tight disk": {func(n []object) {
			recoveryDisk(n[0])["storageAvailable"] = float64(29 * recoveryGiB)
		}, false},
		"the other disk is switched off": {func(n []object) {
			valueObject(n[0], "spec", "disks", temporaryAttachedDiskName)["allowScheduling"] = false
		}, false},
		"the other disk has too little free space": {func(n []object) {
			valueObject(n[0], "status", "diskStatus", temporaryAttachedDiskName)["storageAvailable"] = float64(24 * recoveryGiB)
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			nodes, replicas, bindings := additionalRecoveryCapacityFixture()
			for _, node := range nodes {
				recoveryDisk(node)["storageAvailable"] = float64(28 * recoveryGiB)
			}
			tc.change(nodes)
			err := verifyRecoveryClaimCapacity("5Gi", nodes, replicas, nil, nil, bindings)
			if (err == nil) != tc.accepts {
				t.Fatalf("accepted = %t, want %t: %v", err == nil, tc.accepts, err)
			}
		})
	}
	// With no unpromised space on any disk of a host, Longhorn falls back to an
	// arbitrary candidate, which may be the tight one.
	nodes, replicas, bindings := additionalRecoveryCapacityFixture()
	for _, node := range nodes {
		recoveryDisk(node)["storageAvailable"] = float64(28 * recoveryGiB)
	}
	host := bindings[0].Node
	filler := resource("filler")
	extra := valueObject(nodes[0], "status", "diskStatus", temporaryAttachedDiskName)
	if len(extra) == 0 {
		t.Fatal("the first fixture host must carry an attached disk")
	}
	filler["spec"] = object{"dataEngine": "v2", "nodeID": host, "diskID": text(extra, "diskUUID"),
		"diskPath": text(extra, "diskPath"), "volumeSize": strconv.FormatUint(50*recoveryGiB, 10)}
	extra["storageScheduled"] = float64(50 * recoveryGiB)
	extra["scheduledReplica"] = object{"filler": float64(50 * recoveryGiB)}
	if err := verifyRecoveryClaimCapacity("5Gi", nodes, append(replicas, filler), nil, nil, bindings); err == nil {
		t.Fatal("an arbitrary fallback placement on the tight disk was accepted")
	}
}

// Longhorn picks a host before its disk, so a tight disk matters on its own host. It is
// reached from another one only when that host is picked although none of its disks scores.
func TestRecoveryCapacityJudgesATightDiskOnItsOwnHost(t *testing.T) {
	for name, tc := range map[string]struct {
		attached uint64
		accepts  bool
	}{
		"the other host has only disks with little unpromised space": {52, true},
		"its disks cover the request only together":                  {50, false},
	} {
		t.Run(name, func(t *testing.T) {
			nodes, replicas, bindings := additionalRecoveryCapacityFixture()
			for _, node := range nodes[1:] {
				recoveryDisk(node)["storageAvailable"] = float64(28 * recoveryGiB)
			}
			fill := func(disk object, id string, gib, available uint64) {
				filler := resource(id)
				filler["spec"] = object{"dataEngine": "v2", "nodeID": text(nodes[0], "metadata", "name"), "diskID": text(disk, "diskUUID"),
					"diskPath": text(disk, "diskPath"), "volumeSize": strconv.FormatUint(gib*recoveryGiB, 10)}
				replicas = append(replicas, filler)
				ledger := valueObject(disk, "scheduledReplica")
				ledger[id] = float64(gib * recoveryGiB)
				scheduled, _ := nativeObservationUint(disk["storageScheduled"])
				disk["storageScheduled"] = float64(scheduled + gib*recoveryGiB)
				disk["storageAvailable"] = float64(available*recoveryGiB + scheduled)
			}
			fill(recoveryDisk(nodes[0]), "filler-original", 60, 68)
			fill(valueObject(nodes[0], "status", "diskStatus", temporaryAttachedDiskName), "filler-attached", tc.attached, 55)
			if err := verifyRecoveryClaimCapacity("5Gi", nodes, replicas, nil, nil, bindings); (err == nil) != tc.accepts {
				t.Fatalf("accepted = %t, want %t", err == nil, tc.accepts)
			}
		})
	}
}

func TestAttachedSchedulingProjectionKeepsTheOriginalFailureDomains(t *testing.T) {
	nodes, replicas, bindings := additionalRecoveryCapacityFixture()
	s := inventory{storageNodes: nodes, replicas: replicas, attached: map[string]cnpgRecoveryDiskBinding{}}
	for _, binding := range bindings {
		if binding.DiskName == temporaryAttachedDiskName {
			s.attached[binding.Node] = binding
		}
	}
	for _, node := range s.storageNodes {
		primary := recoveryDisk(node)
		primary["storageAvailable"] = float64((95 * recoveryGiB) / 4)
		primary["conditions"] = []any{
			object{"type": "Ready", "status": "True"},
			object{"type": "Schedulable", "status": "False", "reason": "DiskPressure"},
		}
		if s.attached[text(node, "metadata", "name")].DiskUUID != "" {
			valueObject(node, "spec", "disks", temporaryAttachedDiskName)["allowScheduling"] = false
		}
	}
	selected := bindings[0].Node
	main, err := projectAttachedScheduling(s, selected, false)
	if err != nil {
		t.Fatal(err)
	}
	qualify := func(s inventory) error {
		return verifyRecoveryClaimCapacity(corootClickHouseDataSize, s.storageNodes, s.replicas, nil, nil, bindings)
	}
	if qualify(main) == nil {
		t.Fatal("one new disk gave a false three-domain readiness verdict")
	}
	expected, err := projectAttachedScheduling(s, selected, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := qualify(expected); err != nil {
		t.Fatal("the independently verified planned placement did not qualify", err)
	}
	if qualify(s) == nil || value(s.storageNodes[0], "spec", "disks", temporaryAttachedDiskName, "allowScheduling") != false {
		t.Fatal("the projection changed the live registration snapshot")
	}
	status := valueObject(s.storageNodes[0], "status", "diskStatus", temporaryAttachedDiskName)
	status["diskUUID"] = "replaced"
	if _, err := projectAttachedScheduling(s, selected, false); err == nil {
		t.Fatal("a replaced disk was counted under the existing enrollment")
	}
}

func TestAdditionalDisksPreserveExistingArchiveCustody(t *testing.T) {
	_, _, primary := recoveryCapacityFixture()
	activated := cnpgStorageEnvironment{Disks: primary}
	expanded := cnpgStorageEnvironment{Disks: slices.Clone(primary)}
	for _, binding := range primary {
		if binding.Selection == temporaryReserveSelection {
			binding.DiskName = temporaryReserveDiskName
		} else {
			binding.DiskName = "longhorn-v2-attached"
		}
		binding.DiskUUID = "extra-" + binding.DiskUUID
		expanded.Disks = append(expanded.Disks, binding)
	}
	if !recoveryStoragePreservesArchive(expanded, activated) {
		t.Fatal("proved disk additions invalidated the original archive custody")
	}
	later := expanded
	later.Disks = slices.Clone(expanded.Disks)
	later.Disks[3].DiskUUID = "replaced"
	if recoveryStoragePreservesArchive(later, expanded) {
		t.Fatal("replaced additional disk was treated as the archived disk")
	}
	later.Disks[3].DiskUUID = later.Disks[0].DiskUUID
	if recoveryStoragePreservesArchive(later, activated) {
		t.Fatal("an alias of a primary disk was treated as additional capacity")
	}
}

func TestRecoveryCapacityIncludesOnlyTheBoundTemporaryReserve(t *testing.T) {
	nodes, replicas, bindings := recoveryCapacityFixture()
	for i, primary := range bindings {
		if primary.Selection != "temporary-v2-1" {
			continue
		}
		extra := primary
		extra.DiskName, extra.DiskUUID = "longhorn-v2-retained", "retained-disk"
		bindings = append(bindings, extra)
		disks := valueObject(nodes[i], "spec", "disks")
		disks[extra.DiskName] = blockDisksFor("r-longhorn")["longhorn-v2"]
		status := object{
			"diskUUID": extra.DiskUUID, "diskPath": text(disks, extra.DiskName, "path"),
			"diskType": "block", "diskDriver": "aio", "instanceManagerName": extra.InstanceManager,
			"storageMaximum": float64(95 * recoveryGiB), "storageAvailable": float64(70 * recoveryGiB),
			"storageScheduled": float64(0), "scheduledReplica": object{},
			"conditions": []any{object{"type": "Ready", "status": "True"}, object{"type": "Schedulable", "status": "True"}},
		}
		valueObject(nodes[i], "status", "diskStatus")[extra.DiskName] = status
		if err := verifyRecoveryClaimCapacity("10Gi", nodes, replicas, nil, nil, bindings); err != nil {
			t.Fatalf("known reserve on the verified temporary host was rejected: %v", err)
		}
		disks[extra.DiskName] = retainedReserveDiskSpec(false)
		if err := verifyRecoveryClaimCapacity("10Gi", nodes, replicas, nil, nil, bindings); err != nil {
			t.Fatalf("an owned disabled reserve prevented using the original disks: %v", err)
		}
		if err := verifyRecoveryClaimCapacity("10Gi", nodes, replicas, nil, nil, bindings[:len(bindings)-1]); err == nil {
			t.Fatal("an enabled raw disk outside the native inventory was accepted")
		}
		ledger := recoveryDisk(nodes[i])
		conditions := ledger["conditions"]
		free := ledger["storageAvailable"]
		ledger["conditions"] = []any{object{"type": "Ready", "status": "True"}, object{"type": "Schedulable", "status": "False", "reason": "DiskPressure"}}
		ledger["storageAvailable"] = float64((95 * recoveryGiB) / 4)
		if err := verifyRecoveryClaimCapacity("10Gi", nodes, replicas, nil, nil, bindings); err == nil {
			t.Fatal("a disabled reserve was counted as available for new placements")
		}
		disks[extra.DiskName] = retainedReserveDiskSpec(true)
		if err := verifyRecoveryClaimCapacity("10Gi", nodes, replicas, nil, nil, bindings); err != nil {
			t.Fatalf("the scheduler excludes the pressured primary, and the reserve covers that host: %v", err)
		}
		ledger["conditions"], ledger["storageAvailable"] = conditions, free
		name := text(replicas[i], "metadata", "name")
		ledger["storageScheduled"] = float64(87 * recoveryGiB)
		ledger["scheduledReplica"] = object{name: float64(87 * recoveryGiB)}
		valueObject(replicas[i], "spec")["volumeSize"] = strconv.FormatUint(87*recoveryGiB, 10)
		if err := verifyRecoveryClaimCapacity("10Gi", nodes, replicas, nil, nil, bindings); err != nil {
			t.Fatalf("the verified reserve should satisfy the original host's placement: %v", err)
		}
		status["storageAvailable"] = float64(35 * recoveryGiB)
		if err := verifyRecoveryClaimCapacity("10Gi", nodes, replicas, nil, nil, bindings); err == nil {
			t.Fatal("a host without a disk that preserves the physical reserve was accepted")
		}
		status["storageAvailable"] = float64(70 * recoveryGiB)
		other := (i + 1) % len(nodes)
		recoveryDisk(nodes[other])["storageAvailable"] = float64(20 * recoveryGiB)
		if err := verifyRecoveryClaimCapacity("10Gi", nodes, replicas, nil, nil, bindings); err == nil {
			t.Fatal("another disk on the same host cannot replace the missing third host")
		}
		recoveryDisk(nodes[other])["storageAvailable"] = float64(70 * recoveryGiB)
		bindings[len(bindings)-1].NodeUID = "foreign-node"
		if err := verifyRecoveryClaimCapacity("10Gi", nodes, replicas, nil, nil, bindings); err == nil {
			t.Fatal("a supplemental disk with a different host identity was accepted")
		}
		return
	}
	t.Fatal("missing the reviewed temporary reserve host")
}

func TestRecoveryCapacityRejectsStaleOrIncompleteDiskAccounting(t *testing.T) {
	for name, change := range map[string]func([]object, []object, []cnpgRecoveryDiskBinding){
		"quoted native free bytes": func(n []object, _ []object, _ []cnpgRecoveryDiskBinding) {
			recoveryDisk(n[0])["storageAvailable"] = "75161927680"
		},
		"unknown allocation": func(n []object, _ []object, _ []cnpgRecoveryDiskBinding) {
			recoveryDisk(n[0])["storageScheduled"] = float64(21 * recoveryGiB)
		},
		"replica missing from ledger": func(n []object, _ []object, _ []cnpgRecoveryDiskBinding) {
			recoveryDisk(n[0])["scheduledReplica"] = object{}
		},
		"retained failed replica omitted": func(_ []object, r []object, _ []cnpgRecoveryDiskBinding) {
			r[0]["spec"].(object)["failedAt"] = "2026-11-01T00:00:00Z"
			r[0]["spec"].(object)["volumeSize"] = "22548578304"
		},
		"pending V2 placement": func(_ []object, r []object, _ []cnpgRecoveryDiskBinding) { r[0]["spec"].(object)["diskID"] = "" },
		"replaced storage node": func(n []object, _ []object, _ []cnpgRecoveryDiskBinding) {
			n[0]["metadata"].(object)["uid"] = "replacement"
		},
		"replaced disk": func(n []object, _ []object, _ []cnpgRecoveryDiskBinding) {
			recoveryDisk(n[0])["diskUUID"] = "replacement"
		},
		"different manager": func(n []object, _ []object, _ []cnpgRecoveryDiskBinding) {
			recoveryDisk(n[0])["instanceManagerName"] = "replacement"
		},
		"disk unschedulable": func(n []object, _ []object, _ []cnpgRecoveryDiskBinding) {
			recoveryDisk(n[0])["conditions"] = readyConditions()
		},
		"wrong reserve": func(n []object, _ []object, _ []cnpgRecoveryDiskBinding) {
			value(n[0], "spec", "disks", "longhorn-v2").(object)["storageReserved"] = float64(0)
		},
		"logical overcommit": func(n []object, _ []object, _ []cnpgRecoveryDiskBinding) {
			recoveryDisk(n[0])["storageMaximum"] = float64(9 * recoveryGiB)
			recoveryDisk(n[0])["storageAvailable"] = float64(9 * recoveryGiB)
		},
		"non-SPDK raw maximum": func(n []object, _ []object, _ []cnpgRecoveryDiskBinding) {
			recoveryDisk(n[0])["storageMaximum"] = float64((stagingRawDiskGiB + 1) * recoveryGiB)
		},
		"original retained raw path": func(n []object, _ []object, b []cnpgRecoveryDiskBinding) {
			for i, binding := range b {
				if binding.Selection == "temporary-v2-1" {
					recoveryDisk(n[i])["diskPath"] = "/dev/mapper/luks2-r-longhorn"
				}
			}
		},
		"duplicate selection":  func(_ []object, _ []object, b []cnpgRecoveryDiskBinding) { b[1].Selection = b[0].Selection },
		"duplicate bound disk": func(_ []object, _ []object, b []cnpgRecoveryDiskBinding) { b[1].DiskUUID = b[0].DiskUUID },
	} {
		t.Run(name, func(t *testing.T) {
			n, r, b := recoveryCapacityFixture()
			change(n, r, b)
			if err := verifyRecoveryClaimCapacity("10Gi", n, r, nil, nil, b); err == nil {
				t.Fatal("incomplete recovery capacity accepted")
			}
		})
	}
}

func TestRecoveryCapacityRequiresStrictPhysicalFreeFloor(t *testing.T) {
	n, r, b := recoveryCapacityFixture()
	const q = 10 * recoveryGiB
	floor := uint64(95*recoveryGiB) / 4
	for _, delta := range []uint64{0, 1} {
		recoveryDisk(n[0])["storageAvailable"] = float64(floor + q + 6*recoveryGiB + delta)
		err := verifyRecoveryClaimCapacity("10Gi", n, r, nil, nil, b)
		if (err == nil) != (delta == 1) {
			t.Fatalf("strict physical floor with delta %d: %v", delta, err)
		}
	}
}

func TestRecoveryCapacityPreservesLogicalReserveAtTheNativeBoundary(t *testing.T) {
	n, r, b := recoveryCapacityFixture()
	path, name := text(r[0], "spec", "diskPath"), text(r[0], "spec", "nodeID")
	// Thin volumes may reserve 3.2 times the 91 GiB that is usable on a 95 GiB
	// disk: 291.2 GiB, less the 10 GiB request and the 2 GiB margin.
	const permitted = 91*recoveryGiB*32/10 - 12*recoveryGiB
	for _, delta := range []uint64{0, 1} {
		ledger := object{}
		for i, bytes := range []uint64{90 * recoveryGiB, 90 * recoveryGiB, 90 * recoveryGiB, permitted - 270*recoveryGiB + delta} {
			id := fmt.Sprintf("thin-%d", i)
			ledger[id] = float64(bytes)
			replica := resource(id)
			replica["spec"] = object{"dataEngine": "v2", "nodeID": name, "diskID": b[0].DiskUUID, "diskPath": path,
				"volumeSize": strconv.FormatUint(bytes, 10)}
			r = append(r, replica)
		}
		recoveryDisk(n[0])["storageScheduled"] = float64(permitted + delta)
		recoveryDisk(n[0])["scheduledReplica"] = ledger
		err := verifyRecoveryClaimCapacity("10Gi", n, slices.Clone(r[1:]), nil, nil, b)
		if (err == nil) != (delta == 0) {
			t.Fatalf("logical boundary with delta %d: %v", delta, err)
		}
		r = r[:len(r)-len(ledger)]
	}
}

func TestRecoveryCapacityKeepsThePhysicalFloorForThinVolumes(t *testing.T) {
	n, r, b := recoveryCapacityFixture()
	// Nearly nothing is reserved here, so only the free space can refuse.
	recoveryDisk(n[0])["storageAvailable"] = float64(95*recoveryGiB/4 + 15*recoveryGiB)
	if err := verifyRecoveryClaimCapacity("10Gi", n, r, nil, nil, b); err == nil {
		t.Fatal("thin provisioning weakened the physical free-space floor")
	}
}

func TestRecoveryCapacityRefusesUnsupportedOrConcurrentAllocations(t *testing.T) {
	n, r, b := recoveryCapacityFixture()
	for _, size := range []string{"", "0Gi", "10G", "10240Mi", "1Ti", "97Gi", "18446744073709551615Gi"} {
		if err := verifyRecoveryClaimCapacity(size, n, r, nil, nil, b); err == nil {
			t.Fatalf("unreviewed size %q accepted", size)
		}
	}
	if verifyRecoveryClaimCapacity("10Gi", n, r, []object{resource("backing")}, nil, b) == nil || verifyRecoveryClaimCapacity("10Gi", n, r, nil, []object{resource("shard")}, b) == nil || verifyRecoveryClaimCapacity("10Gi", n, r, nil, nil, b[:2]) == nil {
		t.Fatal("unreviewed backing image, shard, or incomplete replica roster accepted")
	}
}
