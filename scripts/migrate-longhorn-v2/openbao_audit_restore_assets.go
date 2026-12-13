package main

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

const (
	openBaoAuditRestoreOwner = "storage.platform.devantler.tech/openbao-audit-restore"
	openBaoAuditRestoreClaim = "restored-audit"
	openBaoAuditRestoreRead  = `exec 2>/dev/null
test -f /audit-restored/audit.log
test ! -L /audit-restored/audit.log
test -s /audit-restored/audit.log
printf '%s\n' OPENBAO_AUDIT_RESTORE=READABLE
exec sleep 5400`
)

type openBaoAuditRecoveryAssets struct {
	namespace, network, claim, modifiers, restore object
}

func openBaoAuditRestoreAssets(run string, source openBaoAuditSnapshot, helper string) (openBaoAuditRecoveryAssets, error) {
	var zero openBaoAuditRecoveryAssets
	member := source.Pod.Name
	backupRun, exactBackup := strings.CutPrefix(source.Backup.Name, "openbao-audit-"+member+"-")
	digest, pinnedHelper := strings.CutPrefix(helper, "docker.io/velero/velero@sha256:")
	if !validCanonicalRunID(run) || !exactBackup || !validCanonicalRunID(backupRun) || backupRun == run ||
		!knownOpenBaoMember(member) || source.Pod.Namespace != openBaoNamespace || source.Backup.Namespace != "velero" ||
		source.ParentPhase != "Completed" || source.Bytes == 0 || source.Bytes > 40*recoveryGiB || !pinnedHelper || !retentionDigest.MatchString(digest) {
		return zero, errOpenBaoAuditArchive
	}
	namespace := openBaoAuditRestoreNamespacePrefix + run
	labels := object{openBaoAuditRestoreOwner: run, "velero.io/exclude-from-backup": "true"}
	assetMetadata := func(name, ns string) object {
		return object{"name": name, "namespace": ns, "labels": labels}
	}
	modifier, err := openBaoAuditRestoreModifiers(labels, member, helper)
	if err != nil {
		return zero, err
	}
	modName := namespace + "-modifiers"
	// Size the temporary destination for the uncompressed payload plus room
	// for the filesystem and Velero's restore completion markers.
	requiredGiB := (source.Bytes+recoveryGiB-1)/recoveryGiB + 2
	return openBaoAuditRecoveryAssets{
		namespace: object{"apiVersion": "v1", "kind": "Namespace", "metadata": object{"name": namespace, "labels": object{
			openBaoAuditRestoreOwner: run, "velero.io/exclude-from-backup": "true",
			"pod-security.kubernetes.io/enforce": "restricted", "pod-security.kubernetes.io/enforce-version": "latest",
		}}},
		network: object{"apiVersion": "cilium.io/v2", "kind": "CiliumNetworkPolicy", "metadata": assetMetadata(namespace, namespace),
			"spec": object{"endpointSelector": object{}, "ingressDeny": []any{object{"fromEntities": []any{"all"}}},
				"egressDeny": []any{object{"toEntities": []any{"all"}}}}},
		claim: object{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": assetMetadata(openBaoAuditRestoreClaim, namespace),
			"spec": object{"accessModes": []any{"ReadWriteOnce"}, "volumeMode": "Filesystem", "storageClassName": "longhorn-v2",
				"resources": object{"requests": object{"storage": fmt.Sprintf("%dGi", requiredGiB)}}}},
		modifiers: object{"apiVersion": "v1", "kind": "ConfigMap", "metadata": assetMetadata(modName, "velero"),
			"immutable": true, "data": object{"audit-restore.json": modifier}},
		restore: object{"apiVersion": "velero.io/v1", "kind": "Restore", "metadata": assetMetadata(namespace, "velero"),
			"spec": object{"backupName": source.Backup.Name, "includedNamespaces": []any{openBaoNamespace},
				"namespaceMapping": object{openBaoNamespace: namespace}, "includedResources": []any{"pods"},
				"excludedResources": []any{"persistentvolumes", "persistentvolumeclaims"}, "restorePVs": false,
				"includeClusterResources": false, "existingResourcePolicy": "none", "itemOperationTimeout": "70m0s",
				"labelSelector":    object{"matchLabels": object{openBaoAuditPodLabel: member}},
				"resourceModifier": object{"kind": "ConfigMap", "name": modName}}},
	}, nil
}

func openBaoAuditRestoreModifiers(labels object, member, helper string) (string, error) {
	spec, err := json.Marshal(openBaoAuditRestorePodSpec(helper))
	if err != nil {
		return "", err
	}
	labelJSON, err := json.Marshal(labels)
	if err != nil {
		return "", err
	}
	// Copy only the Velero restore UID argument. The replacement PodSpec uses
	// a single blank audit claim and removes the archived OpenBao process.
	patches := []any{
		object{"operation": "test", "path": "/spec/initContainers/0/name", "value": "restore-wait"},
		object{"operation": "test", "path": "/spec/initContainers/0/command", "value": `["/velero-restore-helper"]`},
		object{"operation": "copy", "from": "/spec/initContainers/0/args", "path": "/auditRestoreArguments"},
		object{"operation": "replace", "path": "/spec", "value": string(spec)},
		object{"operation": "move", "from": "/auditRestoreArguments", "path": "/spec/initContainers/0/args"},
		object{"operation": "add", "path": "/metadata/labels", "value": string(labelJSON)},
		object{"operation": "add", "path": "/metadata/annotations", "value": "{}"},
		object{"operation": "add", "path": "/metadata/ownerReferences", "value": "[]"},
	}
	config, err := json.Marshal(object{"version": "v1", "resourceModifierRules": []any{object{
		"conditions": object{"groupResource": "pods", "resourceNameRegex": "^" + regexp.QuoteMeta(member) + "$",
			"namespaces": []any{openBaoNamespace}, "labelSelector": object{"matchLabels": object{openBaoAuditPodLabel: member}}},
		"patches": patches,
	}}})
	return string(config), err
}

func openBaoAuditRestorePodSpec(helper string) object {
	init := openBaoVolumeContainer("restore-wait", []any{"/velero-restore-helper"},
		[]any{object{"name": "audit", "mountPath": "/restores/audit"}})
	init["image"] = helper
	reader := openBaoVolumeContainer("verify", []any{"bash", "-ec", openBaoAuditRestoreRead},
		[]any{object{"name": "audit", "mountPath": "/audit-restored", "readOnly": true}})
	return object{"restartPolicy": "Never", "automountServiceAccountToken": false, "enableServiceLinks": false,
		"activeDeadlineSeconds": float64(5400), "nodeSelector": object{"kubernetes.io/os": "linux", "kubernetes.io/arch": "amd64"},
		"affinity": openBaoAuditBaselinePreference(),
		"securityContext": object{"runAsNonRoot": true, "runAsUser": float64(100), "runAsGroup": float64(1000), "fsGroup": float64(1000),
			"fsGroupChangePolicy": "OnRootMismatch", "seccompProfile": object{"type": "RuntimeDefault"}},
		"containers": []any{reader}, "initContainers": []any{init},
		"volumes": []any{object{"name": "audit", "persistentVolumeClaim": object{"claimName": openBaoAuditRestoreClaim}}}}
}
