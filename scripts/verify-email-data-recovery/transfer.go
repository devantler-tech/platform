package main

import "errors"

const recoveryBackupVolumePolicy = "velero-daily-volume-policies"

func backupManifest(i invocation) object {
	o := recoveryManifest(i, "Backup", i.namespace+"-backup", "velero", "velero.io/v1")
	o["spec"] = object{
		// Velero v1.18 backs PVC data through the related claim item. Excluding
		// claims leaves only scratch-volume receipts even when the Backup completes.
		"includedNamespaces": []any{"private-mail"}, "includedResources": []any{"pods", "persistentvolumeclaims"}, "includeClusterResources": false,
		"labelSelector":   object{"matchLabels": object{"statefulset.kubernetes.io/pod-name": "private-mail-0"}},
		"snapshotVolumes": false, "defaultVolumesToFsBackup": true, "storageLocation": "default", "ttl": "24h0m0s",
		"resourcePolicy": object{"kind": "configmap", "name": recoveryBackupVolumePolicy},
	}
	return o
}
func downloadManifest(i invocation, snapshot string) object {
	o := recoveryManifest(i, "DataDownload", i.namespace+"-download", "velero", "velero.io/v2alpha1")
	o["spec"] = object{"targetVolume": object{"pvc": "data", "namespace": i.namespace, "pv": ""}, "backupStorageLocation": "default", "datamover": "velero", "snapshotID": snapshot, "sourceNamespace": "private-mail", "operationTimeout": "10m0s", "nodeOS": "linux"}
	return o
}

func proveRestoredStorage(pvc, pv, volume object, i invocation, claimUID, sourceVolume string) error {
	return proveClaimStorage(pvc, pv, volume, i, "data", claimUID, sourceVolume)
}

func proveClaimStorage(pvc, pv, volume object, i invocation, claim, claimUID, sourceVolume string) error {
	ps, vs := child(pvc, "spec"), child(pv, "spec")
	pm, vm := child(pv, "metadata"), child(volume, "metadata")
	name := text(pm, "name")
	ref, csi := child(vs, "claimRef"), child(vs, "csi")
	if claimUID == "" || sourceVolume == "" || name == "" || name == sourceVolume || text(pm, "uid") == "" || text(child(pvc, "metadata"), "uid") != claimUID || text(child(pvc, "status"), "phase") != "Bound" || text(ps, "storageClassName") != i.namespace || text(ps, "volumeName") != name || text(ref, "uid") != claimUID || text(ref, "name") != claim || text(ref, "namespace") != i.namespace || text(vs, "persistentVolumeReclaimPolicy") != "Delete" || text(csi, "driver") != "driver.longhorn.io" || text(csi, "volumeHandle") != name || text(vm, "name") != name || text(vm, "uid") == "" {
		return errors.New("restored-storage-identity")
	}
	spec := child(volume, "spec")
	for _, stage := range []string{"nodeStageSecretRef", "nodePublishSecretRef", "nodeExpandSecretRef"} {
		key := child(csi, stage)
		if text(key, "name") != "storage-key" || text(key, "namespace") != i.namespace {
			return errors.New("restored-storage-key")
		}
	}
	if spec["encrypted"] != true || spec["numberOfReplicas"] != float64(i.replicas()) || text(spec, "dataEngine") != "v2" {
		return errors.New("restored-storage-encryption")
	}
	return nil
}
