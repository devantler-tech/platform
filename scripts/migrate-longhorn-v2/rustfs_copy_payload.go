package main

import (
	_ "embed"
	"errors"
)

const (
	rustFSCopyOwner = "storage.platform.devantler.tech/rustfs-copy-owner"
	rustFSCopyLabel = "storage.platform.devantler.tech/rustfs-copy-run"
)

var errRustFSCopy = errors.New("the retained RustFS source and V2 copy target are unverified")

//go:embed rustfs_copy_payload.sh
var rustFSCopyScript string

func rustFSCopyPod(r rustFSStageRecord, run, source string) (object, error) {
	if !r.valid() || !r.Detached || !validBenchmarkOwner(run, source) || run == r.Run || run == r.AttemptRun {
		return nil, errRustFSCopy
	}
	mounts := []any{
		object{"name": "source", "mountPath": "/source", "readOnly": true},
		object{"name": "destination", "mountPath": "/destination"},
	}
	volumes := []any{
		object{"name": "source", "persistentVolumeClaim": object{"claimName": r.Original.Name, "readOnly": true}},
		object{"name": "destination", "persistentVolumeClaim": object{"claimName": r.Claim.Name}},
	}
	pod := rustFSFilePod("copy", r.Node, run, source, rustFSCopyScript, 1200, mounts, volumes)
	container := value(pod, "spec", "containers").([]any)[0].(object)
	container["terminationMessagePath"] = "/dev/termination-log"
	container["terminationMessagePolicy"] = "File"
	return pod, nil
}

func rustFSDataCopyPod(r rustFSCopyRecord) (object, error) {
	pod, err := rustFSCopyPod(r.Stage, r.Run, r.Source)
	if err != nil {
		return nil, err
	}
	if r.CopyRetryRun != "" || r.ReusedStage {
		value(pod, "spec", "containers").([]any)[0].(object)["args"] = []any{"rustfs-copy", "retry-staged-copy"}
	}
	return pod, nil
}

func rustFSFilePod(operation, node, run, source, script string, seconds float64, mounts, volumes []any) object {
	return object{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": object{
			"namespace": rustFSNamespace, "name": "rustfs-v2-" + operation + "-" + run,
			"labels":      object{rustFSCopyLabel: run, "velero.io/exclude-from-backup": "true"},
			"annotations": object{rustFSCopyOwner: run + ":" + source},
		},
		"spec": object{
			"nodeSelector":  object{"kubernetes.io/hostname": node},
			"affinity":      storageBaselineNodePreference(),
			"restartPolicy": "Never", "automountServiceAccountToken": false, "enableServiceLinks": false,
			"hostUsers": false, "activeDeadlineSeconds": seconds,
			"securityContext": object{
				"runAsNonRoot": true, "runAsUser": float64(10001), "runAsGroup": float64(10001),
				"seccompProfile": object{"type": "RuntimeDefault"},
			},
			"containers": []any{object{
				"name": operation, "image": fleetDMMySQLImage, "imagePullPolicy": "IfNotPresent",
				"command": []any{"/bin/bash", "-c", script},
				"securityContext": object{
					"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true, "runAsNonRoot": true,
					"capabilities": object{"drop": []any{"ALL"}}, "seccompProfile": object{"type": "RuntimeDefault"},
				},
				"resources": object{
					"requests": object{"cpu": "100m", "memory": "128Mi"},
					"limits":   object{"cpu": "1", "memory": "256Mi"},
				},
				"volumeMounts": mounts,
			}},
			"volumes": volumes,
		},
	}
}
