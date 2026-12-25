package main

import _ "embed"

const (
	signInCopyImage = "docker.io/badouralix/curl-jq@sha256:7f3c18b2a7d72e8f6f89d5395f171d37a83d6015b6de718e5f4c5396305981b7"
	signInCopyOwner = "storage.platform.devantler.tech/sign-in-copy-owner"
	signInCopyLabel = "storage.platform.devantler.tech/sign-in-copy-run"
)

var signInCopyIsolation = storageCopyIsolationScope{
	Namespace: signInCopyNamespace, Label: signInCopyLabel, Prefix: "lh-sign-in-deny-",
}

//go:embed sign_in_copy_payload.sh
var signInCopyPayload string

func signInCopyClaim(run, source string) object {
	return object{
		"apiVersion": "v1", "kind": "PersistentVolumeClaim",
		"metadata": object{
			"name": signInCopyTarget, "namespace": signInCopyNamespace,
			"labels": object{"velero.io/exclude-from-backup": "true"},
			"annotations": object{
				signInCopyOwner: run + ":" + source, "kustomize.toolkit.fluxcd.io/prune": "disabled",
			},
		},
		"spec": object{
			"storageClassName": "longhorn-v2", "accessModes": []any{"ReadWriteOnce"}, "volumeMode": "Filesystem",
			"resources": object{"requests": object{"storage": signInCopySize}},
		},
	}
}

func signInCopyGate(run, source string) object {
	return object{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": object{
			"name": "lh-sign-in-gate-" + run, "namespace": signInCopyNamespace,
			"annotations": object{signInCopyOwner: run + ":" + source},
		},
		"data": object{"state": "hold"},
	}
}

func signInCopyPod(run, source, node, generation string) object {
	const guardedCopy = `set -eu
printf '%s\n' CODEX_SIGN_IN_COPY=WAITING_FOR_ISOLATION
remaining=600
while test "$remaining" -gt 0 && test "$(cat /gate/state)" != "$4"; do
  sleep 1
  remaining=$((remaining - 1))
done
test "$(cat /gate/state)" = "$4"
set -- "$1" "$2" "$3"
`
	mounts := []any{
		object{"name": "source", "mountPath": "/source", "readOnly": true},
		object{"name": "destination", "mountPath": "/destination"},
		object{"name": "gate", "mountPath": "/gate", "readOnly": true},
	}
	volumes := []any{
		object{"name": "source", "persistentVolumeClaim": object{"claimName": signInCopyOriginal, "readOnly": true}},
		object{"name": "destination", "persistentVolumeClaim": object{"claimName": signInCopyTarget}},
		object{"name": "gate", "configMap": object{"name": "lh-sign-in-gate-" + run, "defaultMode": float64(292)}},
	}
	copyContainer := signInCopyContainer("copy", []any{"sh", "-ec", guardedCopy + signInCopyPayload,
		"sign-in-copy", "/source", "/destination", generation, run + ":" + source})
	copyContainer["volumeMounts"] = mounts
	return object{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": object{
			"name": "lh-sign-in-copy-" + run, "namespace": signInCopyNamespace,
			"labels":      object{signInCopyLabel: run},
			"annotations": object{signInCopyOwner: run + ":" + source, "backup.velero.io/backup-volumes-excludes": "source,destination"},
		},
		"spec": object{
			"restartPolicy": "Never", "automountServiceAccountToken": false, "enableServiceLinks": false,
			"hostUsers": true, "activeDeadlineSeconds": float64(900), "dnsPolicy": "None",
			"dnsConfig": object{"nameservers": []any{"127.0.0.1"}},
			"securityContext": object{
				"runAsNonRoot": true, "runAsUser": float64(65532), "runAsGroup": float64(65532),
				"fsGroup": float64(65532), "fsGroupChangePolicy": "OnRootMismatch",
				"seccompProfile": object{"type": "RuntimeDefault"},
			},
			"affinity": object{"nodeAffinity": object{"requiredDuringSchedulingIgnoredDuringExecution": object{
				"nodeSelectorTerms": []any{object{"matchExpressions": []any{object{
					"key": "kubernetes.io/hostname", "operator": "In", "values": []any{node},
				}}}},
			}}},
			"volumes": volumes, "initContainers": []any{copyContainer},
			"containers": []any{signInCopyContainer("hold", []any{"sleep", "180"})},
		},
	}
}

func signInCopyContainer(name string, command []any) object {
	return object{
		"name": name, "image": signInCopyImage, "imagePullPolicy": "IfNotPresent", "command": command,
		"securityContext": object{
			"runAsNonRoot": true, "allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true,
			"seLinuxOptions": object{}, "capabilities": object{"drop": []any{"ALL"}},
			"seccompProfile": object{"type": "RuntimeDefault"},
		},
		"resources": object{
			"requests": object{"cpu": "25m", "memory": "32Mi"},
			"limits":   object{"cpu": "250m", "memory": "128Mi"},
		},
	}
}
