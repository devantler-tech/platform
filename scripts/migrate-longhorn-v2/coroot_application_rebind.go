package main

import (
	"errors"
	"reflect"
	"strconv"
)

var errCorootApplicationRebind = errors.New("the copied Coroot application storage binding is unverified")

type corootApplicationRebind struct {
	Run, Source, Checksum string
	Stage                 corootApplicationStageRecord
	Owner                 benchmarkResource
}

func (r corootApplicationRebind) releasedStorage(original, destination, backend object) bool {
	if _, err := corootApplicationCopySource(r.Stage, r.Run, r.Source); err != nil ||
		!retentionDigest.MatchString(r.Checksum) || !stageResourceMatches(r.Owner, "coroot", corootApplicationNamespace) {
		return false
	}
	old := r.Stage.Before.Members[r.Stage.Ordinal].Source
	handle, err := strconv.ParseUint(old.Handle, 10, 64)
	disk := corootApplicationProviderDisk(old)
	return err == nil && handle > 0 && handle < 1<<53 && strconv.FormatUint(handle, 10) == old.Handle &&
		keeperReleasedPV(original, disk.PV, disk.Claim, "hcloud", hetznerCSIDriver, old.Handle) &&
		disk.PV.UID != r.Stage.PV.UID && disk.PV.Name != r.Stage.PV.Name &&
		text(original, "spec", "csi", "fsType") == "ext4" &&
		text(original, "spec", "capacity", "storage") == corootApplicationVolumeSize &&
		text(destination, "spec", "capacity", "storage") == corootApplicationVolumeSize &&
		recoveredNativeObject(backend, "longhorn.io/v1beta2", "Volume", "longhorn-system") &&
		benchmarkIdentity(backend) == r.Stage.Volume && text(backend, "spec", "dataEngine") == "v2" &&
		text(backend, "spec", "size") == strconv.FormatUint(10*recoveryGiB, 10) &&
		value(backend, "spec", "numberOfReplicas") == float64(3) && verifyBenchmarkDetachedBackendState(backend) == nil
}

func (r corootApplicationRebind) desiredClaim() object {
	return object{"apiVersion": "v1", "kind": "PersistentVolumeClaim",
		"metadata": object{
			"name": r.Stage.Before.Members[r.Stage.Ordinal].Source.Claim, "namespace": corootApplicationNamespace,
			"labels": object{
				"app.kubernetes.io/component": "coroot", "app.kubernetes.io/managed-by": "coroot-operator",
				"app.kubernetes.io/part-of": "coroot",
			},
			"annotations": object{corootApplicationCopyOwner: r.Run + ":" + r.Source},
			"ownerReferences": []any{object{
				"apiVersion": "coroot.com/v1", "kind": "Coroot", "name": r.Owner.Name, "uid": r.Owner.UID,
				"controller": true, "blockOwnerDeletion": true,
			}},
		},
		"spec": object{
			"volumeName": r.Stage.PV.Name, "storageClassName": "longhorn-v2", "volumeMode": "Filesystem",
			"accessModes": []any{"ReadWriteOnce"}, "resources": object{"requests": object{"storage": corootApplicationVolumeSize}},
		}}
}

func (r corootApplicationRebind) replacement(original, destination, backend object) (object, error) {
	if !r.releasedStorage(original, destination, backend) ||
		!keeperReleasedPV(destination, r.Stage.PV, r.Stage.Claim, "longhorn-v2", "driver.longhorn.io", r.Stage.Volume.Name) {
		return nil, errCorootApplicationRebind
	}
	return r.desiredClaim(), nil
}

func (r corootApplicationRebind) step(original, destination, backend, replacement object) (bool, []object, error) {
	if !r.releasedStorage(original, destination, backend) {
		return false, nil, errCorootApplicationRebind
	}
	id := benchmarkIdentity(replacement)
	phase := text(replacement, "status", "phase")
	if (phase != "Pending" && phase != "Bound") || !r.matchesReplacementClaim(replacement) {
		return false, nil, errCorootApplicationRebind
	}
	if keeperRetainedPVBinding(destination, r.Stage.PV, id, "longhorn-v2", "driver.longhorn.io", r.Stage.Volume.Name) {
		return phase == "Bound" && text(destination, "status", "phase") == "Bound", nil, nil
	}
	if phase != "Pending" ||
		!keeperReleasedPV(destination, r.Stage.PV, r.Stage.Claim, "longhorn-v2", "driver.longhorn.io", r.Stage.Volume.Name) {
		return false, nil, errCorootApplicationRebind
	}
	return false, []object{
		{"op": "test", "path": "/spec/claimRef/uid", "value": r.Stage.Claim.UID},
		{"op": "test", "path": "/spec/persistentVolumeReclaimPolicy", "value": "Retain"},
		{"op": "replace", "path": "/spec/claimRef", "value": object{
			"apiVersion": "v1", "kind": "PersistentVolumeClaim", "name": id.Name, "namespace": id.Namespace, "uid": id.UID,
		}},
	}, nil
}

func (r corootApplicationRebind) matchesReplacementClaim(claim object) bool {
	old := r.Stage.Before.Members[r.Stage.Ordinal].Source
	id, desired := benchmarkIdentity(claim), r.desiredClaim()
	return recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", corootApplicationNamespace) &&
		id.Name == old.Claim && id.UID != old.ClaimUID && id.UID != r.Stage.Claim.UID &&
		reflect.DeepEqual(value(claim, "spec"), value(desired, "spec")) &&
		reflect.DeepEqual(value(claim, "metadata", "ownerReferences"), value(desired, "metadata", "ownerReferences")) &&
		text(claim, "metadata", "annotations", corootApplicationCopyOwner) == r.Run+":"+r.Source &&
		text(claim, "metadata", "labels", "velero.io/exclude-from-backup") != "true"
}
