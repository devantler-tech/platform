package main

import _ "embed"

const (
	fleetDMCopyOwner   = "storage.platform.devantler.tech/fleetdm-mysql-copy"
	fleetDMCopyLabel   = "storage.platform.devantler.tech/fleetdm-mysql-copy-run"
	fleetDMCopyPodStem = "fleetdm-mysql-copy-"
	fleetDMCopyGate    = "fleetdm-mysql-copy-gate-"
)

var fleetDMCopyIsolation = storageCopyIsolationScope{
	Namespace: fleetDMNamespace, Label: fleetDMCopyLabel, Prefix: "fleetdm-mysql-copy-deny-",
}

//go:embed fleetdm_mysql_copy_payload.sh
var fleetDMCopyPayload string

func fleetDMMySQLCopyGate(run, source string) object {
	return object{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": object{"name": fleetDMCopyGate + run, "namespace": fleetDMNamespace,
			"annotations": object{fleetDMCopyOwner: run + ":" + source}},
		"data": object{"state": "hold"}}
}

func fleetDMMySQLCopyPod(run, source, node, claim string) object {
	const wait = `set -euo pipefail
printf '%s\n' '` + fleetDMCopyWaiting + `'
for ((n=0; n<420; n++)); do
    if [[ $(< /gate/state) == "$1" ]]; then break; fi
    sleep 1
done
[[ $(< /gate/state) == "$1" ]]
`
	pod := fleetDMStageProbe(run, source, node, claim)
	pod["metadata"] = object{
		"name": fleetDMCopyPodStem + run, "namespace": fleetDMNamespace,
		"labels":      object{fleetDMCopyLabel: run},
		"annotations": object{fleetDMCopyOwner: run + ":" + source},
	}
	spec := valueObject(pod, "spec")
	spec["activeDeadlineSeconds"] = float64(1800)
	spec["volumes"] = []any{
		object{"name": "original", "persistentVolumeClaim": object{"claimName": fleetDMMySQLClaim, "readOnly": true}},
		object{"name": "destination", "persistentVolumeClaim": object{"claimName": claim}},
		object{"name": "gate", "configMap": object{"name": fleetDMCopyGate + run, "defaultMode": float64(292)}},
	}
	containers, _ := spec["containers"].([]any)
	verify, _ := containers[0].(object)
	security := valueObject(verify, "securityContext")
	spec["initContainers"] = []any{object{
		"name": "copy", "image": fleetDMMySQLImage, "imagePullPolicy": "IfNotPresent",
		"command": []any{"/bin/bash", "-c", wait + fleetDMCopyPayload, "fleetdm-mysql-copy", run + ":" + source},
		"volumeMounts": []any{
			object{"name": "original", "mountPath": "/original", "readOnly": true},
			object{"name": "destination", "mountPath": "/destination"},
			object{"name": "gate", "mountPath": "/gate", "readOnly": true},
		},
		"securityContext": security,
		"resources": object{
			"requests": object{"cpu": "50m", "memory": "32Mi"},
			"limits":   object{"cpu": "1", "memory": "128Mi"},
		},
	}}
	verify["command"] = []any{"/bin/sleep", "900"}
	return pod
}
