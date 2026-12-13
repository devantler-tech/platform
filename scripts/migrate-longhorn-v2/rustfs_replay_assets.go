package main

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/devantler-tech/platform/internal/namespaceinventory"
)

const (
	rustFSReplayNamespacePrefix = namespaceinventory.RustFSReplayNamespacePrefix
	rustFSReplayOwner           = "storage.platform.devantler.tech/rustfs-recovery"
	rustFSReplayClaim           = "restored-data"
	rustFSReplayApp             = "rustfs-recovery-reader"
	rustFSReplaySecret          = "rustfs-recovery-credentials"
	rustFSReplayReceiptCommand  = "test -d /data-restored"
)

type rustFSReplayManifests struct {
	namespace, network, claim, modifiers, restore object
}

func rustFSReplayAssets(run string, scope rustFSReplayScope, helper string) (rustFSReplayManifests, error) {
	var zero rustFSReplayManifests
	podName := rustFSArchivePodName.FindStringSubmatch(scope.Pod.Name)
	digest, pinnedHelper := strings.CutPrefix(helper, "docker.io/velero/velero@sha256:")
	if !validCanonicalRunID(run) || len(podName) != 2 || podName[1] != scope.TemplateHash ||
		!stageResourceMatches(scope.Pod, scope.Pod.Name, rustFSNamespace) || !scope.Backup.valid() ||
		!kubeName.MatchString(scope.Backup.Parent.Name) || len(scope.Backup.Parent.Name) > 63 ||
		!pinnedHelper || !retentionDigest.MatchString(digest) {
		return zero, errRustFSReplayScope
	}

	namespace := rustFSReplayNamespacePrefix + run
	labels := object{rustFSReplayOwner: run, "velero.io/exclude-from-backup": "true"}
	metadata := func(name, ns string) object {
		return object{"name": name, "namespace": ns, "labels": labels}
	}
	selector := object{"matchLabels": object{"app": rustFSWorkload, "pod-template-hash": scope.TemplateHash}}
	modifier, err := rustFSReplayPodModifier(scope.Pod.Name, selector, labels, helper)
	if err != nil {
		return zero, err
	}
	modifierName := namespace + "-modifiers"
	minimumGiB := (scope.Backup.Bytes+recoveryGiB-1)/recoveryGiB + 2
	return rustFSReplayManifests{
		namespace: object{"apiVersion": "v1", "kind": "Namespace", "metadata": object{"name": namespace, "labels": object{
			rustFSReplayOwner: run, "velero.io/exclude-from-backup": "true",
			"pod-security.kubernetes.io/enforce": "restricted", "pod-security.kubernetes.io/enforce-version": "latest",
		}}},
		network: object{"apiVersion": "cilium.io/v2", "kind": "CiliumNetworkPolicy", "metadata": metadata(namespace, namespace),
			"spec": object{"endpointSelector": object{}, "ingressDeny": []any{object{"fromEntities": []any{"all"}}},
				"egressDeny": []any{object{"toEntities": []any{"all"}}}}},
		claim: object{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": metadata(rustFSReplayClaim, namespace),
			"spec": object{"accessModes": []any{"ReadWriteOnce"}, "volumeMode": "Filesystem", "storageClassName": "longhorn-v2",
				"resources": object{"requests": object{"storage": fmt.Sprintf("%dGi", minimumGiB)}}}},
		modifiers: object{"apiVersion": "v1", "kind": "ConfigMap", "metadata": metadata(modifierName, "velero"),
			"immutable": true, "data": object{"rustfs-restore.json": modifier}},
		restore: object{"apiVersion": "velero.io/v1", "kind": "Restore", "metadata": metadata(namespace, "velero"),
			"spec": object{"backupName": scope.Backup.Parent.Name, "includedNamespaces": []any{rustFSNamespace},
				"namespaceMapping": object{rustFSNamespace: namespace}, "includedResources": []any{"pods"},
				"excludedResources": []any{"persistentvolumes", "persistentvolumeclaims"}, "restorePVs": false,
				"includeClusterResources": false, "existingResourcePolicy": "none", "itemOperationTimeout": "70m0s",
				"labelSelector": selector, "resourceModifier": object{"kind": "ConfigMap", "name": modifierName}}},
	}, nil
}

func rustFSReplayPodModifier(name string, selector, labels object, helper string) (string, error) {
	spec, err := json.Marshal(rustFSReplayRestorePodSpec(helper))
	if err != nil {
		return "", err
	}
	newLabels, err := json.Marshal(labels)
	if err != nil {
		return "", err
	}
	// Velero creates the restore-wait init with its new Restore UID. Carry
	// that argument into a replacement PodSpec with only the owned claim.
	patches := []object{
		{"operation": "test", "path": "/spec/initContainers/0/name", "value": "restore-wait"},
		{"operation": "test", "path": "/spec/initContainers/0/command", "value": `["/velero-restore-helper"]`},
		{"operation": "copy", "from": "/spec/initContainers/0/args", "path": "/rustfsRestoreArguments"},
		{"operation": "replace", "path": "/spec", "value": string(spec)},
		{"operation": "move", "from": "/rustfsRestoreArguments", "path": "/spec/initContainers/0/args"},
		{"operation": "add", "path": "/metadata/labels", "value": string(newLabels)},
		{"operation": "add", "path": "/metadata/annotations", "value": "{}"},
		{"operation": "add", "path": "/metadata/ownerReferences", "value": "[]"},
		{"operation": "add", "path": "/metadata/finalizers", "value": "[]"},
	}
	config, err := json.Marshal(object{"version": "v1", "resourceModifierRules": []any{object{
		"conditions": object{"groupResource": "pods", "resourceNameRegex": "^" + regexp.QuoteMeta(name) + "$",
			"namespaces": []any{rustFSNamespace}, "labelSelector": selector},
		"patches": patches,
	}}})
	return string(config), err
}

func rustFSReplayRestorePodSpec(helper string) object {
	init := openBaoVolumeContainer("restore-wait", []any{"/velero-restore-helper"},
		[]any{object{"name": "data", "mountPath": "/restores/data"}})
	init["image"] = helper
	receipt := openBaoVolumeContainer("verify", []any{"bash", "-ec", rustFSReplayReceiptCommand},
		[]any{object{"name": "data", "mountPath": "/data-restored", "readOnly": true}})
	spec := rustFSReplayPodBase()
	spec["containers"], spec["initContainers"] = []any{receipt}, []any{init}
	return spec
}

func rustFSReplayPodBase() object {
	return object{"restartPolicy": "Never", "automountServiceAccountToken": false, "enableServiceLinks": false,
		"activeDeadlineSeconds": float64(5400),
		"nodeSelector":          object{"kubernetes.io/os": "linux", "kubernetes.io/arch": "amd64"},
		"securityContext": object{"runAsNonRoot": true, "runAsUser": float64(10001), "runAsGroup": float64(10001), "fsGroup": float64(10001),
			"fsGroupChangePolicy": "OnRootMismatch", "seccompProfile": object{"type": "RuntimeDefault"}},
		"volumes": []any{object{"name": "data", "persistentVolumeClaim": object{"claimName": rustFSReplayClaim}}}}
}

func rustFSReplayApplication(run string) object {
	namespace := rustFSReplayNamespacePrefix + run
	spec := rustFSReplayPodBase()
	spec["activeDeadlineSeconds"] = float64(1800)
	spec["volumes"] = append(spec["volumes"].([]any),
		object{"name": "runtime", "emptyDir": object{"sizeLimit": "128Mi"}})
	secretEnv := func(name string) object {
		return object{"name": name, "valueFrom": object{"secretKeyRef": object{"name": rustFSReplaySecret, "key": name}}}
	}
	container := openBaoVolumeContainer(rustFSWorkload, nil, []any{
		object{"name": "data", "mountPath": "/data"}, object{"name": "runtime", "mountPath": "/tmp"},
	})
	container["image"] = rustFSImage
	delete(container, "command")
	container["resources"] = object{
		"requests": object{"cpu": "50m", "memory": "256Mi"},
		"limits":   object{"cpu": "1", "memory": "1Gi"},
	}
	container["env"] = []any{
		object{"name": "RUSTFS_ADDRESS", "value": "127.0.0.1:9000"},
		object{"name": "RUSTFS_CONSOLE_ENABLE", "value": "false"},
		object{"name": "RUSTFS_VOLUMES", "value": "/data"},
		object{"name": "RUSTFS_OBS_LOG_DIRECTORY", "value": "/tmp"},
		secretEnv("RUSTFS_ACCESS_KEY"), secretEnv("RUSTFS_SECRET_KEY"),
	}
	spec["containers"] = []any{container}
	return object{"apiVersion": "v1", "kind": "Pod",
		"metadata": object{"name": rustFSReplayApp, "namespace": namespace,
			"labels": object{rustFSReplayOwner: run, "velero.io/exclude-from-backup": "true"}},
		"spec": spec}
}
