package main

const (
	corootApplicationStageClaimPrefix = "coroot-app-v2-data-"
	corootApplicationCopyLabel        = "storage.platform.devantler.tech/coroot-app-copy-run"
	corootApplicationCopyOwner        = "storage.platform.devantler.tech/coroot-app-copy-owner"
)

func corootApplicationStageClaim(run, source string) object {
	return object{
		"apiVersion": "v1", "kind": "PersistentVolumeClaim",
		"metadata": object{
			"name": corootApplicationStageClaimPrefix + run, "namespace": corootApplicationNamespace,
			"annotations": object{corootApplicationCopyOwner: run + ":" + source},
		},
		"spec": object{
			"storageClassName": "longhorn-v2", "accessModes": []any{"ReadWriteOnce"}, "volumeMode": "Filesystem",
			"resources": object{"requests": object{"storage": corootApplicationVolumeSize}},
		},
	}
}

func corootApplicationStagePod(run, source, stageRun, hostname string) object {
	const inspect = `set -euo pipefail
test -w /destination
test "$(stat -c %g /destination)" = 65534
entries=$(find /destination -xdev -mindepth 1 -maxdepth 1 ! -name lost+found -printf x -quit)
test -z "$entries"
test ! -L /destination/lost+found
if test -e /destination/lost+found; then
  test -d /destination/lost+found
  recovered=$(find /destination/lost+found -xdev -mindepth 1 -maxdepth 1 -printf x -quit)
  test -z "$recovered"
fi
free=$(df -PB1 -- /destination | awk 'NR==2 {print $4}')
[[ "$free" =~ ^[0-9]+$ ]]
printf 'COROOT_APPLICATION_DESTINATION=READY bytes=%s\n' "$free"
sleep 300
`
	pod := corootApplicationVolumePod("coroot-app-stage-"+run, run, source, stageRun, hostname)
	spec := valueObject(pod, "spec")
	security := valueObject(spec, "securityContext")
	security["fsGroup"], security["fsGroupChangePolicy"] = float64(65534), "OnRootMismatch"
	spec["containers"] = []any{corootKeeperVolumeContainer("verify", []any{"bash", "-ec", inspect},
		[]any{object{"name": "destination", "mountPath": "/destination"}})}
	return pod
}

func corootApplicationVolumePod(name, run, source, stageRun, hostname string) object {
	return object{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": object{
			"name": name, "namespace": corootApplicationNamespace,
			"labels":      object{corootApplicationCopyLabel: run},
			"annotations": object{corootApplicationCopyOwner: run + ":" + source},
		},
		"spec": object{
			"restartPolicy": "Never", "automountServiceAccountToken": false, "enableServiceLinks": false,
			"hostUsers": false, "activeDeadlineSeconds": float64(720),
			"securityContext": object{
				"runAsNonRoot": true, "runAsUser": float64(65534), "runAsGroup": float64(65534),
				"seccompProfile": object{"type": "RuntimeDefault"},
			},
			"affinity": object{"nodeAffinity": object{"requiredDuringSchedulingIgnoredDuringExecution": object{
				"nodeSelectorTerms": []any{object{"matchExpressions": []any{object{
					"key": "kubernetes.io/hostname", "operator": "In", "values": []any{hostname},
				}}}},
			}}},
			"volumes": []any{object{"name": "destination", "persistentVolumeClaim": object{"claimName": corootApplicationStageClaimPrefix + stageRun}}},
		},
	}
}
