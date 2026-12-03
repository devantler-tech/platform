package main

import (
	_ "embed"
	"strconv"
)

const (
	corootApplicationStageClaimPrefix = "coroot-app-v2-data-"
	corootApplicationCopyGatePrefix   = "coroot-app-copy-gate-"
	corootApplicationCopyLabel        = "storage.platform.devantler.tech/coroot-app-copy-run"
	corootApplicationCopyOwner        = "storage.platform.devantler.tech/coroot-app-copy-owner"
)

//go:embed coroot_application_copy_payload.sh
var corootApplicationCopyPayload string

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

func corootApplicationCopyPod(run, source, stageRun string, ordinal int, hostname string) (object, error) {
	if !validBenchmarkOwner(run, source) || !validBenchmarkOwner(stageRun, source) || ordinal < 0 || ordinal > 1 ||
		!providerStatsWorker.MatchString(hostname) {
		return nil, errCorootApplicationStorage
	}
	const wait = `set -eu
printf '%s\n' 'COROOT_APPLICATION_OFFLINE_COPY=WAITING_FOR_ISOLATION'
for ((n=0; n<420; n++)); do
    if [[ $(< /gate/state) == "$1" ]]; then break; fi
    sleep 1
done
[[ $(< /gate/state) == "$1" ]]
`
	original := "data-" + corootApplication + "-" + strconv.Itoa(ordinal)
	pod := corootApplicationVolumePod("coroot-app-copy-"+run, run, source, stageRun, hostname)
	spec := valueObject(pod, "spec")
	spec["activeDeadlineSeconds"] = float64(1200)
	spec["volumes"] = append(value(spec, "volumes").([]any),
		object{"name": "original", "persistentVolumeClaim": object{"claimName": original, "readOnly": true}},
		object{"name": "gate", "configMap": object{"name": corootApplicationCopyGatePrefix + run, "defaultMode": float64(292)}})
	spec["initContainers"] = []any{corootKeeperVolumeContainer("copy",
		[]any{"bash", "-ec", wait + corootApplicationCopyPayload, "coroot-application-copy", run + ":" + source},
		[]any{object{"name": "destination", "mountPath": "/destination"},
			object{"name": "original", "mountPath": "/original", "readOnly": true},
			object{"name": "gate", "mountPath": "/gate", "readOnly": true}})}
	spec["containers"] = []any{corootKeeperVolumeContainer("verify", []any{"sleep", "300"}, nil)}
	return pod, nil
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
