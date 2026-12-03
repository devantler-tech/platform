package main

import (
	_ "embed"

	k8sresource "k8s.io/apimachinery/pkg/api/resource"
)

const (
	releasedV1ArchiveImage       = "ghcr.io/cloudnative-pg/postgresql@sha256:5a5dfbde88d5909fd4938189c141f53fb153f53c519f14907dce9e7c04baa153"
	releasedV1ArchiveRunLabel    = "storage.platform.devantler.tech/released-v1-archive-run"
	releasedV1ArchiveDestination = "archive-v2"
	releasedV1ArchiveGate        = "archive-copy-gate"
)

//go:embed released_v1_archive_payload.sh
var releasedV1ArchivePayload string

type releasedV1ArchiveAssets struct {
	run, source, node, capacity string
}

func newReleasedV1ArchiveAssets(run, source, node, capacity string) (releasedV1ArchiveAssets, error) {
	size, err := k8sresource.ParseQuantity(capacity)
	bytes, exact := size.AsInt64()
	if !validBenchmarkOwner(run, source) || !inventoryTarget.MatchString(node) || err != nil || !exact || bytes < 1<<30 {
		return releasedV1ArchiveAssets{}, errReleasedV1Archive
	}
	return releasedV1ArchiveAssets{run: run, source: source, node: node, capacity: size.String()}, nil
}

func (a releasedV1ArchiveAssets) scope() string { return "longhorn-archive-" + a.run }

func (a releasedV1ArchiveAssets) owner() string { return a.run + ":" + a.source }

func (a releasedV1ArchiveAssets) metadata(name string) object {
	return object{
		"name": name, "namespace": a.scope(),
		"labels":      object{releasedV1ArchiveRunLabel: a.run, "velero.io/exclude-from-backup": "true"},
		"annotations": object{releasedV1ArchiveOwner: a.owner()},
	}
}

func (a releasedV1ArchiveAssets) namespace() object {
	meta := a.metadata(a.scope())
	delete(meta, "namespace")
	valueObject(meta, "labels")["pod-security.kubernetes.io/enforce"] = "restricted"
	return object{"apiVersion": "v1", "kind": "Namespace", "metadata": meta}
}

func (a releasedV1ArchiveAssets) isolation() storageCopyIsolationScope {
	return storageCopyIsolationScope{Namespace: a.scope(), Label: releasedV1ArchiveRunLabel, Prefix: "lh-archive-deny-"}
}

func (a releasedV1ArchiveAssets) destination() object {
	return object{
		"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": a.metadata(releasedV1ArchiveDestination),
		"spec": object{
			"accessModes": []any{"ReadWriteOnce"}, "volumeMode": "Filesystem", "storageClassName": "longhorn-v2",
			"resources": object{"requests": object{"storage": a.capacity}},
		},
	}
}

func (a releasedV1ArchiveAssets) gate() object {
	return object{"apiVersion": "v1", "kind": "ConfigMap", "metadata": a.metadata(releasedV1ArchiveGate), "data": object{"state": "hold"}}
}

func (a releasedV1ArchiveAssets) initializePod() object {
	const verify = `set -euo pipefail
test -w /destination
test "$(stat -c '%g' /destination)" = 26
entry=$(find /destination -mindepth 1 -maxdepth 1 ! -name lost+found -printf x -quit)
test -z "$entry"
printf '%s\n' 'RELEASED_V1_ARCHIVE_DESTINATION=READY'
sleep 180
`
	pod := a.pod("initialize-archive-destination", []any{archiveVolume("destination", releasedV1ArchiveDestination, false)},
		[]any{archiveMount("destination", "/destination", false)}, verify)
	security := valueObject(pod, "spec", "securityContext")
	security["fsGroup"], security["fsGroupChangePolicy"] = float64(26), "OnRootMismatch"
	return pod
}

func (a releasedV1ArchiveAssets) copyPod() object {
	const hold = `set -euo pipefail
printf '%s\n' 'RELEASED_V1_ARCHIVE_COPY=WAITING_FOR_ISOLATION'
for ((waited=0; waited<600; waited++)); do
  if [[ $(< /gate/state) == "$1" ]]; then break; fi
  sleep 1
done
[[ $(< /gate/state) == "$1" ]]
`
	volumes := []any{
		archiveVolume("original", releasedV1ArchiveClaim, true),
		archiveVolume("destination", releasedV1ArchiveDestination, false),
		object{"name": "gate", "configMap": object{"name": releasedV1ArchiveGate, "defaultMode": float64(292)}},
	}
	mounts := []any{archiveMount("original", "/source", true), archiveMount("destination", "/destination", false),
		archiveMount("gate", "/gate", true)}
	return a.pod("copy-archive", volumes, mounts, hold+releasedV1ArchivePayload+"\nsleep 180\n")
}

func archiveVolume(name, claim string, readOnly bool) object {
	source := object{"claimName": claim}
	if readOnly {
		source["readOnly"] = true
	}
	return object{"name": name, "persistentVolumeClaim": source}
}

func archiveMount(name, path string, readOnly bool) object {
	mount := object{"name": name, "mountPath": path}
	if readOnly {
		mount["readOnly"] = true
	}
	return mount
}

func (a releasedV1ArchiveAssets) pod(name string, volumes, mounts []any, command string) object {
	container := object{
		"name": "archive", "image": releasedV1ArchiveImage, "imagePullPolicy": "IfNotPresent",
		"command": []any{"/bin/bash", "-c", command, name, a.owner()}, "volumeMounts": mounts,
		"securityContext": object{
			"runAsNonRoot": true, "allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true,
			"seLinuxOptions": object{}, "capabilities": object{"drop": []any{"ALL"}},
			"seccompProfile": object{"type": "RuntimeDefault"},
		},
		"resources": object{"requests": object{"cpu": "100m", "memory": "64Mi"}, "limits": object{"cpu": "1", "memory": "256Mi"}},
	}
	return object{
		"apiVersion": "v1", "kind": "Pod", "metadata": a.metadata(name),
		"spec": object{
			"restartPolicy": "Never", "automountServiceAccountToken": false, "enableServiceLinks": false,
			"activeDeadlineSeconds": float64(1800), "hostUsers": false,
			"securityContext": object{"runAsNonRoot": true, "runAsUser": float64(26), "runAsGroup": float64(26),
				"seccompProfile": object{"type": "RuntimeDefault"}},
			"nodeSelector": object{"kubernetes.io/hostname": a.node},
			"volumes":      volumes, "containers": []any{container},
		},
	}
}
