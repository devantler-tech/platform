package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"

	"github.com/devantler-tech/platform/internal/namespaceinventory"
)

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
	delete(spec, "nodeSelector")
	spec["affinity"] = object{"nodeAffinity": object{"requiredDuringSchedulingIgnoredDuringExecution": object{
		"nodeSelectorTerms": []any{object{
			"matchExpressions": []any{object{"key": "kubernetes.io/hostname", "operator": "In", "values": []any{node}}},
		}},
	}}}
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

func (c client) verifyFleetDMCopyAdmission(ctx context.Context, record fleetDMCutoverRecord) error {
	stage := record.Witness.Stage
	desired := fleetDMMySQLCopyPod(record.Run, record.Source, stage.Node, stage.Claim.Name)
	body, err := json.Marshal(desired)
	if err != nil {
		return errFleetDMCutoverJournal
	}
	raw, err := c.kubectl(ctx, body, "create", "--filename=/dev/stdin", "--dry-run=server", "--output=json")
	if err != nil {
		return errors.New("the API refused the FleetDM copy pod dry-run")
	}
	return verifyFleetDMCopyPodShape(raw, desired)
}

func verifyFleetDMCopyPodShape(raw []byte, desired object) error {
	var admitted object
	if len(raw) > 65536 || json.Unmarshal(raw, &admitted) != nil || value(admitted, "spec", "nodeSelector") != nil ||
		value(admitted, "spec", "nodeName") != nil {
		return errors.New("the FleetDM copy pod dry-run returned an unexpected placement")
	}
	if mismatch := storageCopyVolumePodShapeMismatch(admitted, desired, fleetDMNamespace, fleetDMCopyOwner); mismatch != "" {
		return fmt.Errorf("the FleetDM copy pod dry-run changed %s", mismatch)
	}
	return nil
}

// Prove the same pinned transport used to check the copy fence before stopping
// the serving database. The fence is installed after the database stops.
func (c client) verifyFleetDMCopyPeerAdmission(ctx context.Context, record fleetDMCutoverRecord) error {
	stage := record.Witness.Stage
	desired := fleetDMMySQLCopyPod(record.Run, record.Source, stage.Node, stage.Claim.Name)
	if err := sourceCurrent(ctx, c.run, record.AttemptSource); err != nil {
		return err
	}
	roster, err := observeBenchmarkAPIServers(ctx, c)
	if err != nil {
		return err
	}
	if err := verifyBenchmarkProviderEndpoints(ctx, os.Getenv("HCLOUD_TOKEN"), roster); err != nil {
		return err
	}
	path := "/api/v1/namespaces/" + fleetDMNamespace + "/pods"
	for _, peer := range roster {
		direct, address, err := namespaceinventory.LoadBenchmarkAdmissionClient(os.Getenv, peer.ExternalIP, "")
		if err != nil {
			return err
		}
		code, raw, err := benchmarkAdmissionRequest(ctx, direct, address, path, http.MethodPost, "application/json", desired)
		direct.CloseIdleConnections()
		if err != nil || code != http.StatusCreated {
			return errors.New("a serving API refused the FleetDM copy pod dry-run")
		}
		if err := verifyFleetDMCopyPodShape(raw, desired); err != nil {
			return err
		}
	}
	return rebindBenchmarkAPIServers(ctx, c, roster)
}
