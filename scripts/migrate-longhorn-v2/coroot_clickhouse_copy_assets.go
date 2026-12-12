package main

import (
	_ "embed"
	"strings"
)

const corootClickHouseCopyPrefix = "coroot-clickhouse-copy-"

//go:embed coroot_clickhouse_copy_payload.sh
var corootClickHouseCopyPayload string

var corootClickHouseCopyIsolation = storageCopyIsolationScope{
	Namespace: corootClickHouseNamespace, Label: corootClickHouseCopyLabel, Prefix: "coroot-clickhouse-copy-deny-",
}

type corootClickHouseCopyResources struct {
	Pod, Gate, Isolation object
}

func (r corootClickHouseCutoverRecord) copyAssets() (corootClickHouseCopyResources, error) {
	if !r.validate() {
		return corootClickHouseCopyResources{}, errCorootClickHouseCutover
	}
	member := r.Stage.Before.Members[r.Stage.Ordinal]
	return corootClickHouseCopyAssets(r.Run, r.Source, member, r.Stage.Claim.Name)
}

func corootClickHouseCopyAssets(run, source string, member corootClickHouseSource, destination string) (corootClickHouseCopyResources, error) {
	stagedRun, staged := strings.CutPrefix(destination, corootClickHouseClaimStem)
	if !validBenchmarkOwner(run, source) || !staged || !benchmarkRunPattern.MatchString(stagedRun) || stagedRun == run ||
		!kubeNamespace.MatchString(member.Node) || member.Pod.Namespace != corootClickHouseNamespace ||
		member.Volume.Namespace != corootClickHouseNamespace ||
		(member.Pod.Name != corootClickHouseController+"-0" && member.Pod.Name != corootClickHouseController+"-1") ||
		member.Volume.Claim != "data-"+member.Pod.Name || member.Volume.RequestedBytes != 35*recoveryGiB {
		return corootClickHouseCopyResources{}, errCorootClickHouseStorage
	}
	gateName := corootClickHouseCopyPrefix + "gate-" + run
	pod := corootClickHouseStagingPod(run, source, member.Node, destination)
	valueObject(pod, "metadata")["name"] = corootClickHouseCopyPrefix + run
	spec := valueObject(pod, "spec")
	spec["activeDeadlineSeconds"] = float64(3600)
	// Stage preparation set the destination group. The copy must never change
	// the ownership of the retained source when the kubelet mounts it.
	security := valueObject(spec, "securityContext")
	delete(security, "fsGroup")
	delete(security, "fsGroupChangePolicy")
	volumes := value(spec, "volumes").([]any)
	spec["volumes"] = append(volumes,
		object{"name": "original", "persistentVolumeClaim": object{"claimName": member.Volume.Claim, "readOnly": true}},
		object{"name": "gate", "configMap": object{"name": gateName, "defaultMode": float64(292)}},
	)
	const wait = `set -euo pipefail
printf '%s\n' 'COROOT_CLICKHOUSE_COPY=WAITING_FOR_ISOLATION'
for ((n=0; n<420; n++)); do
  if [[ $(< /gate/state) == "$1" ]]; then break; fi
  sleep 1
done
[[ $(< /gate/state) == "$1" ]]
`
	copyContainer := corootKeeperVolumeContainer("copy",
		[]any{"bash", "-c", wait + corootClickHouseCopyPayload, "clickhouse-copy", run + ":" + source}, []any{
			object{"name": "destination", "mountPath": "/destination"},
			object{"name": "original", "mountPath": "/source", "readOnly": true},
			object{"name": "gate", "mountPath": "/gate", "readOnly": true},
		})
	copyContainer["resources"] = object{
		"requests": object{"cpu": "100m", "memory": "64Mi"},
		"limits":   object{"cpu": "2", "memory": "256Mi"},
	}
	spec["initContainers"] = []any{copyContainer}
	observer := corootKeeperVolumeContainer("verify", []any{"sleep", "300"}, nil)
	delete(observer, "volumeMounts")
	spec["containers"] = []any{observer}
	return corootClickHouseCopyResources{
		Pod: pod,
		Gate: object{"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": corootClickHouseStagingMetadata(run, source, gateName), "data": object{"state": "hold"}},
		Isolation: corootClickHouseCopyIsolation.denyPolicy(run, source, corootClickHouseCopyOwner),
	}, nil
}
