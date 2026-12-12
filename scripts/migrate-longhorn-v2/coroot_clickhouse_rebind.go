package main

import (
	"errors"
	"reflect"
	"strconv"
)

var errCorootClickHouseRebind = errors.New("the retained ClickHouse storage binding is unverified")

type corootClickHouseRebind struct {
	Run, Source, StageRun, ProviderID              string
	Coroot, OriginalClaim, OriginalPV, StagedClaim benchmarkResource
	DestinationPV, Destination                     benchmarkResource
}

func (r corootClickHouseRebind) replacement(original, destination, backend object) (object, error) {
	if !r.releasedStorage(original, destination, backend) ||
		!keeperReleasedPV(destination, r.DestinationPV, r.StagedClaim, "longhorn-v2", "driver.longhorn.io", r.Destination.Name) {
		return nil, errCorootClickHouseRebind
	}
	return r.desiredClaim(), nil
}

func (r corootClickHouseRebind) desiredClaim() object {
	return object{
		"apiVersion": "v1", "kind": "PersistentVolumeClaim",
		"metadata": object{
			"name": r.OriginalClaim.Name, "namespace": corootClickHouseNamespace,
			"labels": object{
				"app.kubernetes.io/component": "clickhouse", "app.kubernetes.io/managed-by": "coroot-operator",
				"app.kubernetes.io/part-of": "coroot",
			},
			"annotations": object{corootClickHouseCopyOwner: r.Run + ":" + r.Source},
			"ownerReferences": []any{object{
				"apiVersion": "coroot.com/v1", "kind": "Coroot", "name": r.Coroot.Name, "uid": r.Coroot.UID,
				"controller": true, "blockOwnerDeletion": true,
			}},
		},
		"spec": object{
			"volumeName": r.DestinationPV.Name, "storageClassName": "longhorn-v2",
			"accessModes": []any{"ReadWriteOnce"}, "volumeMode": "Filesystem",
			"resources": object{"requests": object{"storage": corootClickHouseDataSize}},
		},
	}
}

func (r corootClickHouseRebind) releasedStorage(original, destination, backend object) bool {
	provider, err := strconv.ParseUint(r.ProviderID, 10, 64)
	return err == nil && provider > 0 && strconv.FormatUint(provider, 10) == r.ProviderID &&
		validBenchmarkOwner(r.Run, r.Source) && r.Coroot.Name == "coroot" &&
		r.Coroot.Namespace == corootClickHouseNamespace && isolationUID.MatchString(r.Coroot.UID) &&
		(r.OriginalClaim.Name == "data-"+corootClickHouseController+"-0" ||
			r.OriginalClaim.Name == "data-"+corootClickHouseController+"-1") &&
		benchmarkRunPattern.MatchString(r.StageRun) &&
		r.StagedClaim.Name == "coroot-clickhouse-v2-data-"+r.StageRun && r.StagedClaim.UID != r.OriginalClaim.UID &&
		r.DestinationPV.Name == "pvc-"+r.StagedClaim.UID && r.Destination.Name == r.DestinationPV.Name &&
		r.DestinationPV.Name != r.OriginalPV.Name && r.DestinationPV.UID != r.OriginalPV.UID &&
		keeperReleasedPV(original, r.OriginalPV, r.OriginalClaim, "hcloud", hetznerCSIDriver, r.ProviderID) &&
		text(original, "spec", "capacity", "storage") == corootClickHouseDataSize &&
		text(destination, "spec", "capacity", "storage") == corootClickHouseDataSize &&
		recoveredNativeObject(backend, "longhorn.io/v1beta2", "Volume", "longhorn-system") &&
		benchmarkIdentity(backend) == r.Destination && text(backend, "spec", "dataEngine") == "v2" &&
		text(backend, "spec", "size") == strconv.FormatUint(35*recoveryGiB, 10) &&
		value(backend, "spec", "numberOfReplicas") == float64(3) && verifyBenchmarkDetachedBackendState(backend) == nil
}

// step authorizes only a compare-and-swap on the destination. It also handles
// a binding which already committed before the caller received its response.
func (r corootClickHouseRebind) step(original, destination, backend, replacement object) (bool, []object, error) {
	identity := benchmarkIdentity(replacement)
	phase := text(replacement, "status", "phase")
	if !r.releasedStorage(original, destination, backend) || !r.matchesReplacementClaim(replacement) ||
		(phase != "Pending" && phase != "Bound") {
		return false, nil, errCorootClickHouseRebind
	}
	if keeperRetainedPVBinding(destination, r.DestinationPV, identity, "longhorn-v2", "driver.longhorn.io", r.Destination.Name) {
		return phase == "Bound" && text(destination, "status", "phase") == "Bound", nil, nil
	}
	if phase != "Pending" || !keeperReleasedPV(destination, r.DestinationPV, r.StagedClaim, "longhorn-v2", "driver.longhorn.io", r.Destination.Name) {
		return false, nil, errCorootClickHouseRebind
	}
	return false, []object{
		{"op": "test", "path": "/spec/claimRef/uid", "value": r.StagedClaim.UID},
		{"op": "test", "path": "/spec/persistentVolumeReclaimPolicy", "value": "Retain"},
		{"op": "replace", "path": "/spec/claimRef", "value": object{
			"apiVersion": "v1", "kind": "PersistentVolumeClaim", "name": identity.Name,
			"namespace": identity.Namespace, "uid": identity.UID,
		}},
	}, nil
}

func (r corootClickHouseRebind) matchesReplacementClaim(claim object) bool {
	desired := r.desiredClaim()
	identity := benchmarkIdentity(claim)
	return recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", corootClickHouseNamespace) &&
		identity.Name == r.OriginalClaim.Name && identity.UID != r.OriginalClaim.UID && identity.UID != r.StagedClaim.UID &&
		text(claim, "metadata", "labels", corootClickHouseBackupExcludeLabel) != "true" &&
		reflect.DeepEqual(value(claim, "spec"), value(desired, "spec")) &&
		reflect.DeepEqual(value(claim, "metadata", "ownerReferences"), value(desired, "metadata", "ownerReferences")) &&
		text(claim, "metadata", "annotations", corootClickHouseCopyOwner) == r.Run+":"+r.Source
}
