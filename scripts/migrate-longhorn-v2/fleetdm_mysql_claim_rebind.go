package main

import (
	"errors"
	"reflect"
)

var errFleetDMClaimRebind = errors.New("the stopped Fleet MySQL controller and its retained source or destination are unverified")

type fleetDMClaimRebind struct {
	Source fleetDMMySQLSource
	Stage  fleetDMStageRecord
}

func (r fleetDMClaimRebind) replacementClaim(helm, sts, original, staged, volume object) (object, error) {
	source := r.Source.Volume
	originalClaim := benchmarkResource{Name: source.Claim, Namespace: source.Namespace, UID: source.ClaimUID}
	originalPV := benchmarkResource{Name: source.PV, UID: source.PVUID}
	if !r.controllerStopped(helm, sts) || originalClaim.Name != fleetDMMySQLClaim || source.RequestedBytes != 20*recoveryGiB ||
		!retainedPVBinding(original, originalPV, originalClaim, fleetDMNamespace, "hcloud", hetznerCSIDriver, source.Handle) ||
		text(original, "status", "phase") != "Released" || text(original, "spec", "capacity", "storage") != fleetDMMySQLSize {
		return nil, errFleetDMClaimRebind
	}
	stage := r.Stage
	if stage.Phase != "staged-detached" || !validBenchmarkOwner(stage.Run, stage.Source) ||
		!stageResourceMatches(stage.Claim, fleetDMStageClaimStem+stage.Run, fleetDMNamespace) ||
		stage.Claim.UID == originalClaim.UID || stage.PV.UID == originalPV.UID || stage.PV.Name == originalPV.Name ||
		stage.PV.Name != "pvc-"+stage.Claim.UID || stage.Volume.Name != stage.PV.Name ||
		!retainedPVBinding(staged, stage.PV, stage.Claim, fleetDMNamespace, "longhorn-v2", "driver.longhorn.io", stage.Volume.Name) ||
		text(staged, "status", "phase") != "Released" || text(staged, "spec", "capacity", "storage") != fleetDMMySQLSize ||
		!recoveredNativeObject(volume, "longhorn.io/v1beta2", "Volume", "longhorn-system") || benchmarkIdentity(volume) != stage.Volume ||
		text(volume, "spec", "dataEngine") != "v2" || text(volume, "spec", "size") != fleetDMStageBytes ||
		value(volume, "spec", "numberOfReplicas") != float64(3) || verifyBenchmarkDetachedBackendState(volume) != nil {
		return nil, errFleetDMClaimRebind
	}
	return fleetDMReplacementClaimAsset(stage.PV.Name), nil
}

func fleetDMReplacementClaimAsset(pv string) object {
	return object{
		"apiVersion": "v1", "kind": "PersistentVolumeClaim",
		"metadata": object{"name": fleetDMMySQLClaim, "namespace": fleetDMNamespace},
		"spec": object{
			"volumeName": pv, "storageClassName": "longhorn-v2", "accessModes": []any{"ReadWriteOnce"},
			"volumeMode": "Filesystem", "resources": object{"requests": object{"storage": fleetDMMySQLSize}},
		},
	}
}

func (r fleetDMClaimRebind) controllerStopped(helm, sts object) bool {
	return r.controllerScaledToZero(helm, sts) && absentOrZero(value(sts, "status", "replicas"))
}

func (r fleetDMClaimRebind) controllerScaledToZero(helm, sts object) bool {
	generation, known := value(sts, "metadata", "generation").(float64)
	return recoveredNativeObject(helm, "helm.toolkit.fluxcd.io/v2", "HelmRelease", fleetDMNamespace) &&
		benchmarkIdentity(helm) == r.Source.HelmRelease && r.Source.HelmRelease.Name == fleetDMNamespace &&
		value(helm, "spec", "suspend") == true &&
		recoveredNativeObject(sts, "apps/v1", "StatefulSet", fleetDMNamespace) &&
		benchmarkIdentity(sts) == r.Source.Controller && r.Source.Controller.Name == fleetDMMySQLController &&
		known && r.Source.Generation > 0 && generation == r.Source.Generation+1 &&
		value(sts, "status", "observedGeneration") == generation && value(sts, "spec", "replicas") == float64(0) &&
		absentOrZero(value(sts, "status", "readyReplicas")) &&
		r.Source.Revision != "" && text(sts, "status", "currentRevision") == r.Source.Revision &&
		text(sts, "status", "updateRevision") == r.Source.Revision &&
		text(sts, "spec", "persistentVolumeClaimRetentionPolicy", "whenDeleted") == "Retain" &&
		text(sts, "spec", "persistentVolumeClaimRetentionPolicy", "whenScaled") == "Retain"
}

// The caller binds the absent consumers and attachment tickets again, then
// patches only the staged PV with UID and resourceVersion preconditions.
func (r fleetDMClaimRebind) rebindChanges(helm, sts, original, staged, volume, replacement object) ([]object, error) {
	desired, err := r.replacementClaim(helm, sts, original, staged, volume)
	if err != nil {
		return nil, err
	}
	uid := text(replacement, "metadata", "uid")
	if !recoveredNativeObject(replacement, "v1", "PersistentVolumeClaim", fleetDMNamespace) ||
		text(replacement, "metadata", "name") != fleetDMMySQLClaim || uid == r.Source.Volume.ClaimUID || uid == r.Stage.Claim.UID ||
		!absentOrEmptyArray(value(replacement, "metadata", "ownerReferences")) ||
		!reflect.DeepEqual(value(replacement, "spec"), value(desired, "spec")) || text(replacement, "status", "phase") != "Pending" {
		return nil, errFleetDMClaimRebind
	}
	return []object{
		{"op": "test", "path": "/spec/claimRef/uid", "value": r.Stage.Claim.UID},
		{"op": "test", "path": "/spec/persistentVolumeReclaimPolicy", "value": "Retain"},
		{"op": "replace", "path": "/spec/claimRef", "value": object{
			"apiVersion": "v1", "kind": "PersistentVolumeClaim", "namespace": fleetDMNamespace, "name": fleetDMMySQLClaim, "uid": uid,
		}},
	}, nil
}
