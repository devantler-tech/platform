package main

const openBaoAuditBackupOwner = "storage.platform.devantler.tech/openbao-audit-backup"

// Velero tests the PV's capacity and CSI driver. The serving audit PV is
// exactly 40 GiB and the Raft PV exactly 10 GiB. Unknown and ephemeral
// volumes are covered by the final skip condition, including size zero.
const openBaoAuditVolumePolicy = `version: v1
volumePolicies:
  - conditions:
      capacity: "40Gi,40Gi"
      storageClass:
        - longhorn-v2
      csi:
        driver: driver.longhorn.io
      pvcPhase:
        - Bound
    action:
      type: fs-backup
  - conditions:
      capacity: ",9223372036854775807"
    action:
      type: skip
`

func openBaoAuditBackupAssets(member, run string) (object, object) {
	name := "openbao-audit-" + member + "-" + run
	metadata := func() object {
		return object{"name": name, "namespace": "velero", "labels": object{openBaoAuditBackupOwner: run}}
	}
	policy := object{"apiVersion": "v1", "kind": "ConfigMap", "metadata": metadata(),
		"immutable": true, "data": object{"policy.yaml": openBaoAuditVolumePolicy}}
	backup := object{"apiVersion": "velero.io/v1", "kind": "Backup", "metadata": metadata(),
		"spec": object{
			"includedNamespaces": []any{"openbao"}, "includedResources": []any{"pods"},
			"labelSelector":           object{"matchLabels": object{"statefulset.kubernetes.io/pod-name": member}},
			"includeClusterResources": false, "snapshotVolumes": false, "snapshotMoveData": false, "defaultVolumesToFsBackup": false,
			"storageLocation": "default", "resourcePolicy": object{"kind": "ConfigMap", "name": name},
			"ttl": "336h0m0s", "itemOperationTimeout": "60m0s",
		}}
	return backup, policy
}

func openBaoAuditBackupTransfers(backup object, transfers []object) []object {
	var attached []object
	parent := benchmarkIdentity(backup)
	for _, transfer := range transfers {
		labels, tags := valueObject(transfer, "metadata", "labels"), valueObject(transfer, "spec", "tags")
		if text(labels, "velero.io/backup-uid") == parent.UID ||
			text(tags, "backup-uid") == parent.UID ||
			text(labels, "velero.io/backup-name") == parent.Name ||
			text(tags, "backup") == parent.Name ||
			controlledBy(transfer, backup) {
			attached = append(attached, transfer)
		}
	}
	return attached
}
