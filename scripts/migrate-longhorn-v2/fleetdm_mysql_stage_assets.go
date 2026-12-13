package main

const (
	fleetDMStageOwner     = "storage.platform.devantler.tech/fleetdm-mysql-stage"
	fleetDMStageLabel     = "storage.platform.devantler.tech/fleetdm-mysql-stage-run"
	fleetDMStageClaimStem = "fleetdm-mysql-v2-"
	fleetDMStageProbeStem = "fleetdm-mysql-stage-"
)

func fleetDMStageMetadata(name, run, source string) object {
	return object{
		"name": name, "namespace": fleetDMNamespace,
		"annotations": object{fleetDMStageOwner: run + ":" + source},
		"labels":      object{fleetDMStageLabel: run},
	}
}

func fleetDMStageClaim(run, source string) object {
	return object{
		"apiVersion": "v1", "kind": "PersistentVolumeClaim",
		"metadata": fleetDMStageMetadata(fleetDMStageClaimStem+run, run, source),
		"spec": object{
			"storageClassName": "longhorn-v2", "accessModes": []any{"ReadWriteOnce"}, "volumeMode": "Filesystem",
			"resources": object{"requests": object{"storage": fleetDMMySQLSize}},
		},
	}
}

func matchesFleetDMStageClaim(claim object, run, source string) bool {
	return recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", fleetDMNamespace) &&
		text(claim, "metadata", "name") == fleetDMStageClaimStem+run &&
		text(claim, "metadata", "annotations", fleetDMStageOwner) == run+":"+source &&
		text(claim, "metadata", "labels", fleetDMStageLabel) == run &&
		value(claim, "metadata", "ownerReferences") == nil && providerRWOFilesystem(claim) &&
		text(claim, "spec", "storageClassName") == "longhorn-v2" &&
		text(claim, "spec", "resources", "requests", "storage") == fleetDMMySQLSize &&
		value(claim, "spec", "selector") == nil && value(claim, "spec", "volumeAttributesClassName") == nil &&
		value(claim, "spec", "dataSource") == nil && value(claim, "spec", "dataSourceRef") == nil
}

func fleetDMStageProbe(run, source, node, claim string) object {
	const verify = `set -eu
test "$(id -u)" = 999
test "$(stat -c '%g' /destination)" = 999
test -w /destination
entry=$(find /destination -mindepth 1 -maxdepth 1 ! -name lost+found -printf x -quit)
test -z "$entry"
printf 'FLEETDM_V2_DESTINATION=READY\n'
sleep 180
`
	return emptyV2FilesystemProbe(fleetDMStageMetadata(fleetDMStageProbeStem+run, run, source),
		node, claim, fleetDMMySQLImage, 999, verify)
}

func emptyV2FilesystemProbe(metadata object, node, claim, image string, identity float64, verify string) object {
	return object{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": metadata,
		"spec": object{
			"nodeSelector":  object{"kubernetes.io/hostname": node},
			"affinity":      storageBaselineNodePreference(),
			"restartPolicy": "Never", "automountServiceAccountToken": false, "enableServiceLinks": false,
			"activeDeadlineSeconds": float64(720), "hostUsers": false,
			"securityContext": object{
				"runAsNonRoot": true, "runAsUser": identity, "runAsGroup": identity,
				"fsGroup": identity, "fsGroupChangePolicy": "OnRootMismatch",
				"seccompProfile": object{"type": "RuntimeDefault"},
			},
			"volumes": []any{object{"name": "destination", "persistentVolumeClaim": object{"claimName": claim}}},
			"containers": []any{object{
				"name": "verify", "image": image, "imagePullPolicy": "IfNotPresent",
				"command":      []any{"/bin/sh", "-ec", verify},
				"volumeMounts": []any{object{"name": "destination", "mountPath": "/destination"}},
				"securityContext": object{
					"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true, "runAsNonRoot": true,
					"seLinuxOptions": object{}, "capabilities": object{"drop": []any{"ALL"}},
					"seccompProfile": object{"type": "RuntimeDefault"},
				},
				"resources": object{
					"requests": object{"cpu": "50m", "memory": "32Mi"},
					"limits":   object{"cpu": "200m", "memory": "64Mi"},
				},
			}},
		},
	}
}

// Match prefer-baseline-nodes so admission does not change the reviewed shape.
func storageBaselineNodePreference() object {
	return object{"nodeAffinity": object{
		"preferredDuringSchedulingIgnoredDuringExecution": []any{
			object{"weight": float64(100), "preference": object{
				"matchExpressions": []any{object{"key": "ksail.io/autoscaled", "operator": "DoesNotExist"}},
			}},
		},
	}}
}
