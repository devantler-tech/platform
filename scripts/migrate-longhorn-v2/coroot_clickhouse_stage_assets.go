package main

const (
	corootClickHouseDataSize           = "35Gi"
	corootClickHouseCopyLabel          = "storage.platform.devantler.tech/coroot-clickhouse-copy-run"
	corootClickHouseCopyOwner          = "storage.platform.devantler.tech/coroot-clickhouse-copy-owner"
	corootClickHouseClaimStem          = "coroot-clickhouse-v2-data-"
	corootClickHouseBackupExcludeLabel = "velero.io/exclude-from-backup"
)

func corootClickHouseStagingMetadata(run, source, name string) object {
	return object{
		"name": name, "namespace": corootClickHouseNamespace,
		"annotations": object{corootClickHouseCopyOwner: run + ":" + source},
	}
}

func corootClickHouseStagingClaim(run, source string) object {
	metadata := corootClickHouseStagingMetadata(run, source, corootClickHouseClaimStem+run)
	metadata["labels"] = object{corootClickHouseBackupExcludeLabel: "true"}
	return object{
		"apiVersion": "v1", "kind": "PersistentVolumeClaim",
		"metadata": metadata,
		"spec": object{
			"storageClassName": "longhorn-v2", "accessModes": []any{"ReadWriteOnce"}, "volumeMode": "Filesystem",
			"resources": object{"requests": object{"storage": corootClickHouseDataSize}},
		},
	}
}

func corootClickHouseStagingPod(run, source, node, claim string) object {
	const inspect = `set -euo pipefail
test -w /destination
free=$(df -PB1 -- /destination | awk 'NR==2 {print $4}')
[[ "$free" =~ ^[0-9]+$ ]]
printf 'COROOT_CLICKHOUSE_DESTINATION=READY bytes=%s\n' "$free"
sleep 300
`
	meta := corootClickHouseStagingMetadata(run, source, "coroot-clickhouse-stage-"+run)
	meta["labels"] = object{corootClickHouseCopyLabel: run}
	valueObject(meta, "annotations")["backup.velero.io/backup-volumes-excludes"] = "destination"
	return object{
		"apiVersion": "v1", "kind": "Pod", "metadata": meta,
		"spec": object{
			"restartPolicy": "Never", "automountServiceAccountToken": false, "enableServiceLinks": false,
			"hostUsers": false, "activeDeadlineSeconds": float64(720),
			"securityContext": object{
				"runAsNonRoot": true, "runAsUser": float64(65534), "runAsGroup": float64(65534),
				"fsGroup": float64(65534), "fsGroupChangePolicy": "OnRootMismatch",
				"seccompProfile": object{"type": "RuntimeDefault"},
			},
			"affinity": object{"nodeAffinity": object{"requiredDuringSchedulingIgnoredDuringExecution": object{
				"nodeSelectorTerms": []any{object{"matchExpressions": []any{object{
					"key": "kubernetes.io/hostname", "operator": "In", "values": []any{node},
				}}}},
			}}},
			"volumes": []any{object{"name": "destination", "persistentVolumeClaim": object{"claimName": claim}}},
			"containers": []any{
				corootKeeperVolumeContainer("verify", []any{"bash", "-ec", inspect},
					[]any{object{"name": "destination", "mountPath": "/destination"}}),
			},
		},
	}
}
