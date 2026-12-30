package main

import (
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

const recoveryGiB = uint64(1024 * 1024 * 1024)

const (
	temporaryAttachedDiskName = "longhorn-v2-attached"
	temporaryAttachedRawID    = "r-longhorn-attached"
)

// Longhorn volumes are thin: a claim reserves its full size but uses only what
// was written. Longhorn limits reservations to this percentage of a disk. The
// separate physical free-space floor below still limits what is really stored.
const longhornOverProvisioningPercent = 320

// longhornMinimalAvailablePercent must equal storageMinimalAvailablePercentage in the
// Longhorn HelmRelease. It is temporarily below the default of 25 (platform#7947).
// The capacity checks in this package still keep 25% free, so no migration can use
// the room that is meant for repairs.
const longhornMinimalAvailablePercent = 15

// The most a disk may have reserved, using Longhorn's own scheduling formula.
func longhornLogicalLimit(maximum, reserve uint64) uint64 {
	return (maximum - reserve) * longhornOverProvisioningPercent / 100
}

// Captured after independent verification of the prepared encrypted raw
// partition and running instance-manager process. This is a continuity binding,
// not evidence that a caller may infer from the capacity response itself.
type cnpgRecoveryDiskBinding struct {
	Selection, Node, NodeUID, DiskUUID, InstanceManager string
	DiskName                                            string `json:",omitempty"`
}

// Additional disks provide capacity in their primary disk's original domain.
func recoveryAdditionalDiskLayout(b cnpgRecoveryDiskBinding) (string, uint64, bool) {
	switch {
	case b.DiskName == temporaryReserveDiskName && b.Selection == temporaryReserveSelection:
		return "r-longhorn", permanentRawDiskGiB, true
	case b.DiskName == temporaryAttachedDiskName && attachedTemporaryPoolRole(b.Selection) == "v1":
		return temporaryAttachedRawID, attachedCapacityGB, true
	default:
		return "", 0, false
	}
}

func recoveryDiskSharesDomain(extra, primary cnpgRecoveryDiskBinding) bool {
	return primary.Node != "" && extra.Selection == primary.Selection && extra.Node == primary.Node &&
		extra.NodeUID == primary.NodeUID && extra.InstanceManager == primary.InstanceManager
}

// Checks one fresh allocation snapshot, not an atomic reservation. The caller
// must prove the reviewed overprovisioning and 25% minimum-free settings, the V2
// runtime, complete inventories and exclusive proof allocation ownership; then
// re-read immediately before creation and verify all three actual replicas.
// Physical free space already includes snapshots and orphans: subtracting
// Volume.status.actualSize here would count existing storage twice.
func verifyRecoveryClaimCapacity(claimSize string, nodes, replicas, backingImages, shards []object, bindings []cnpgRecoveryDiskBinding) error {
	refused := errors.New("isolated recovery lacks current capacity on three bound raw disks")
	// The reviewed recoveries use whole GiB claims. This strict subset is already
	// above Longhorn's CSI minimum and aligned to its 2 MiB allocation boundary.
	// Other Kubernetes quantity forms require a reviewed sizing change.
	if !strings.HasSuffix(claimSize, "Gi") {
		return refused
	}
	units := strings.TrimSuffix(claimSize, "Gi")
	size, err := strconv.ParseUint(units, 10, 64)
	if err != nil || size == 0 || size > 96 || units != strconv.FormatUint(size, 10) ||
		len(bindings) < len(temporaryV2Selections) || len(bindings) > 2*len(temporaryV2Selections) ||
		len(backingImages) != 0 || len(shards) != 0 {
		return refused
	}
	request := size * recoveryGiB
	nodeIndex, err := indexed(nodes)
	if err != nil {
		return refused
	}
	if _, err = indexed(replicas); err != nil {
		return refused
	}
	type capacityDisk struct {
		cnpgRecoveryDiskBinding
		name, path string
		maximum    uint64
	}
	byDisk := map[string]capacityDisk{}
	primaries := map[string]cnpgRecoveryDiskBinding{}
	byNode, byNodeUID := map[string]bool{}, map[string]bool{}
	specs := map[string]map[string]object{}
	var additional []cnpgRecoveryDiskBinding
	for _, b := range bindings {
		if !slices.Contains(temporaryV2Selections[:], b.Selection) || b.Node == "" || b.NodeUID == "" ||
			b.DiskUUID == "" || b.InstanceManager == "" || byDisk[b.DiskUUID].DiskUUID != "" {
			return refused
		}
		diskName, rawID, maximum := "longhorn-v2", temporaryRawID(b.Selection), uint64(stagingRawDiskGiB)
		if b.DiskName == "" {
			if primaries[b.Selection].Node != "" || byNode[b.Node] || byNodeUID[b.NodeUID] {
				return refused
			}
			primaries[b.Selection], byNode[b.Node], byNodeUID[b.NodeUID] = b, true, true
		} else {
			raw, boundMaximum, valid := recoveryAdditionalDiskLayout(b)
			if !valid {
				return refused
			}
			additional = append(additional, b)
			diskName, rawID, maximum = b.DiskName, raw, boundMaximum
		}
		expected := blockDisksFor(rawID)["longhorn-v2"].(object)
		if specs[b.Node] == nil {
			specs[b.Node] = map[string]object{}
		}
		if specs[b.Node][diskName] != nil {
			return refused
		}
		specs[b.Node][diskName] = expected
		byDisk[b.DiskUUID] = capacityDisk{b, diskName, text(expected, "path"), maximum * recoveryGiB}
	}
	if len(primaries) != len(temporaryV2Selections) {
		return refused
	}
	for _, disk := range additional {
		if !recoveryDiskSharesDomain(disk, primaries[disk.Selection]) {
			return refused
		}
	}
	for name, expected := range specs {
		node := nodeIndex[name]
		disks := valueObject(node, "spec", "disks")
		if len(disks) != len(expected) || len(valueObject(node, "status", "diskStatus")) != len(expected) {
			return refused
		}
		for diskName, spec := range expected {
			if diskName != "longhorn-v2" {
				enabled, ok := value(disks, diskName, "allowScheduling").(bool)
				if !ok {
					return refused
				}
				spec["allowScheduling"] = enabled
			}
			if !reviewedBlockDisk(disks[diskName], spec) {
				return refused
			}
		}
	}
	assigned := map[string]object{}
	for disk := range byDisk {
		assigned[disk] = object{}
	}
	for _, r := range replicas {
		engine, disk := text(r, "spec", "dataEngine"), text(r, "spec", "diskID")
		if engine == "v1" {
			if byDisk[disk].DiskUUID != "" {
				return refused
			}
			continue
		}
		b, bound := byDisk[disk]
		if engine != "v2" || !bound || text(r, "spec", "nodeID") != b.Node || text(r, "spec", "diskPath") != b.path {
			return refused
		}
		// Native accounting charges every assigned Replica, including failed,
		// stopped, inactive and retained copies. Do not filter by health/state.
		bytes, parseErr := strconv.ParseUint(text(r, "spec", "volumeSize"), 10, 64)
		if parseErr != nil || bytes == 0 || bytes > b.maximum {
			return refused
		}
		assigned[disk][text(r, "metadata", "name")] = float64(bytes)
	}
	eligibleHosts, chosenHosts, tightHosts := map[string]bool{}, map[string]bool{}, map[string]bool{}
	unpromisedOnHost := map[string]uint64{}
	for _, b := range byDisk {
		n := nodeIndex[b.Node]
		status, _ := value(n, "status").(object)
		d := valueObject(n, "status", "diskStatus", b.name)
		if text(n, "metadata", "uid") != b.NodeUID || value(n, "spec", "allowScheduling") != true || value(n, "spec", "evictionRequested") == true || !ready(status) || !ready(d) ||
			text(d, "diskUUID") != b.DiskUUID || text(d, "diskPath") != b.path || text(d, "diskType") != "block" || text(d, "diskDriver") != "aio" || text(d, "instanceManagerName") != b.InstanceManager {
			return refused
		}
		maximum, maxOK := nativeObservationUint(d["storageMaximum"])
		available, freeOK := nativeObservationUint(d["storageAvailable"])
		scheduled, scheduledOK := nativeObservationUint(d["storageScheduled"])
		ledger, ledgerOK := d["scheduledReplica"].(object)
		backing, backingOK := d["scheduledBackingImage"].(object)
		const reserve, margin = 4 * recoveryGiB, 2 * recoveryGiB
		if !maxOK || !freeOK || !scheduledOK || maximum < reserve || maximum > b.maximum || available > maximum || scheduled > longhornLogicalLimit(maximum, reserve) || !ledgerOK || !reflect.DeepEqual(ledger, assigned[b.DiskUUID]) || (d["scheduledBackingImage"] != nil && !backingOK) || len(backing) != 0 {
			return refused
		}
		limit := longhornLogicalLimit(maximum, reserve)
		var total uint64
		for _, raw := range ledger {
			bytes, valid := nativeObservationUint(raw)
			if !valid || bytes == 0 || bytes > maximum || total+bytes > limit {
				return refused
			}
			total += bytes
		}
		if total != scheduled {
			return refused
		}
		if value(n, "spec", "disks", b.name, "allowScheduling") == false {
			continue
		}
		if !cnpgCondition(object{"status": d}, "Schedulable") {
			conditions, _ := value(d, "conditions").([]any)
			pressure := false
			for _, raw := range conditions {
				condition, _ := raw.(object)
				if text(condition, "type") == "Schedulable" && text(condition, "status") == "False" && text(condition, "reason") == "DiskPressure" {
					pressure = true
				}
			}
			if !pressure {
				return refused
			}
			continue
		}
		// Longhorn excludes disks above its logical limit before choosing a
		// placement. Another disk on this host can cover the allocation.
		if scheduled+request > limit {
			continue
		}
		// Longhorn 1.13.1 scores a disk by the free space it has not promised yet
		// (getDiskWithMostBalanceScore). It chooses a disk where that covers the
		// request, and passes over the others while such a disk exists.
		unpromised := available - min(available, reserve+scheduled)
		unpromisedOnHost[b.Node] += unpromised
		// Stronger than the native scheduler: retain both reviewed reserves in
		// physical headroom as well as logical commitments. Strict > matches
		// Longhorn's physical free-space rule; SPDK usable maximum may be less
		// than the independently measured raw partition.
		if scheduled+request+margin > limit || available <= request+reserve+margin || available-request-reserve-margin <= maximum/4 {
			if unpromised >= request {
				return refused
			}
			tightHosts[b.Node] = true
			continue
		}
		eligibleHosts[b.Node] = true
		if unpromised > request {
			chosenHosts[b.Node] = true
		}
	}
	if len(eligibleHosts) != len(temporaryV2Selections) {
		return refused
	}
	// Longhorn takes the hosts with a disk that scores first, one copy each. For the
	// remaining hosts it falls back to an arbitrary candidate, which must not be a disk
	// that lacks the reviewed reserves: a host with such a disk needs one that scores. A
	// host whose disks cover the request only together is taken first as well, but no disk
	// scores there, so the fallback would reach the disks of every host.
	for _, b := range primaries {
		if !chosenHosts[b.Node] && (tightHosts[b.Node] || len(tightHosts) != 0 && unpromisedOnHost[b.Node] >= request) {
			return refused
		}
	}
	return nil
}
