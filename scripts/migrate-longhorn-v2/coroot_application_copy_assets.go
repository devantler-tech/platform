package main

import (
	_ "embed"
	"strconv"
	"strings"
)

const (
	corootApplicationStageClaimPrefix = "coroot-app-v2-data-"
	corootApplicationCopyPodPrefix    = "coroot-app-copy-"
	corootApplicationCopyGatePrefix   = "coroot-app-copy-gate-"
	corootApplicationCopyLabel        = "storage.platform.devantler.tech/coroot-app-copy-run"
	corootApplicationCopyOwner        = "storage.platform.devantler.tech/coroot-app-copy-owner"
)

//go:embed coroot_application_copy_payload.sh
var corootApplicationCopyPayload string

var corootApplicationCopyIsolation = storageCopyIsolationScope{
	Namespace: corootApplicationNamespace, Label: corootApplicationCopyLabel, Prefix: "coroot-app-copy-deny-",
}

func corootApplicationCopyGate(run, source string) object {
	return object{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": object{
			"name": corootApplicationCopyGatePrefix + run, "namespace": corootApplicationNamespace,
			"annotations": object{corootApplicationCopyOwner: run + ":" + source},
		},
		"data": object{"state": "hold"}}
}

func corootApplicationCopyPod(stage corootApplicationStageRecord, run, source string) (object, error) {
	original, err := corootApplicationCopySource(stage, run, source)
	if err != nil {
		return nil, err
	}
	member := stage.Before.Members[stage.Ordinal]
	const waitForIsolation = `set -euo pipefail
printf '%s\n' 'COROOT_APPLICATION_OFFLINE_COPY=WAITING_FOR_ISOLATION'
for ((elapsed=0; elapsed<420; elapsed++)); do
  if [[ $(< /gate/state) == "$1" ]]; then break; fi
  sleep 1
done
[[ $(< /gate/state) == "$1" ]]
`
	pod := corootApplicationVolumePod(corootApplicationCopyPodPrefix+run, run, source, stage.Run, member.Node.Name)
	spec := valueObject(pod, "spec")
	spec["activeDeadlineSeconds"] = float64(1800)
	spec["volumes"] = append(value(spec, "volumes").([]any),
		object{"name": "source", "persistentVolumeClaim": object{"claimName": original, "readOnly": true}},
		object{"name": "gate", "configMap": object{"name": corootApplicationCopyGatePrefix + run, "defaultMode": float64(292)}})
	spec["initContainers"] = []any{corootKeeperVolumeContainer("copy",
		[]any{"bash", "-c", waitForIsolation + corootApplicationCopyPayload, "coroot-app-copy", run + ":" + source},
		[]any{
			object{"name": "source", "mountPath": "/source", "readOnly": true},
			object{"name": "destination", "mountPath": "/destination"},
			object{"name": "gate", "mountPath": "/gate", "readOnly": true},
		})}
	observer := corootKeeperVolumeContainer("verify", []any{"sleep", "300"}, nil)
	delete(observer, "volumeMounts")
	spec["containers"] = []any{observer}
	return pod, nil
}

func corootApplicationCopyChecksum(pod object) string {
	if text(pod, "status", "phase") != "Running" || !ready(valueObject(pod, "status")) {
		return ""
	}
	transfer := corootKeeperCopyStatus(pod)
	exit := valueObject(transfer, "state", "terminated")
	if value(exit, "exitCode") != float64(0) || text(exit, "reason") != "Completed" {
		return ""
	}
	checksum, exact := strings.CutPrefix(strings.TrimSuffix(text(exit, "message"), "\n"),
		"COROOT_APPLICATION_OFFLINE_COPY=VERIFIED checksum=")
	if !exact || !retentionDigest.MatchString(checksum) {
		return ""
	}
	return checksum
}

func corootApplicationCopySource(stage corootApplicationStageRecord, run, source string) (string, error) {
	if !stage.validate() || stage.Phase != "staged-detached" ||
		!validBenchmarkOwner(run, source) || run == stage.Run || run == stage.AttemptRun {
		return "", errCorootApplicationStage
	}
	member := stage.Before.Members[stage.Ordinal]
	original := "data-" + corootApplication + "-" + strconv.Itoa(stage.Ordinal)
	claim := benchmarkResource{Name: member.Source.Claim, Namespace: member.Source.Namespace, UID: member.Source.ClaimUID}
	if !stageResourceMatches(claim, original, corootApplicationNamespace) ||
		!stageResourceMatches(benchmarkResource{Name: member.Source.PV, UID: member.Source.PVUID}, member.Source.PV, "") ||
		!benchmarkDynamicVolume.MatchString(member.Source.PV) ||
		claim.UID == stage.Claim.UID || member.Source.PVUID == stage.PV.UID ||
		member.Source.RequestedBytes != 2*recoveryGiB {
		return "", errCorootApplicationStage
	}
	return original, nil
}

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
