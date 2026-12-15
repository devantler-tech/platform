package main

import (
	"encoding/json"
	"fmt"
	"regexp"
)

const filesystemReplayRestrictedContainer = `has(c.securityContext) && c.securityContext.allowPrivilegeEscalation == false &&
		c.securityContext.readOnlyRootFilesystem && c.securityContext.runAsNonRoot &&
		(!has(c.securityContext.privileged) || !c.securityContext.privileged) &&
		!has(c.securityContext.runAsUser) && !has(c.securityContext.runAsGroup) &&
		c.securityContext.capabilities.drop == ["ALL"] &&
		(!has(c.securityContext.capabilities.add) || size(c.securityContext.capabilities.add) == 0) &&
		!has(c.securityContext.procMount) && !has(c.restartPolicy) &&
		!has(c.env) && !has(c.envFrom) && !has(c.lifecycle) && !has(c.volumeDevices) &&
		!has(c.livenessProbe) && !has(c.readinessProbe) && !has(c.startupProbe) &&
		!has(c.ports) && (!has(c.stdin) || !c.stdin) && (!has(c.tty) || !c.tty) &&
		c.volumeMounts.all(m, !has(m.subPath) && !has(m.subPathExpr) && !has(m.mountPropagation))`

type filesystemReplayManifests struct {
	namespace, network, claim, modifiers, restore object
}

type filesystemReplaySpec struct {
	Namespace, OwnerLabel, Run, Claim, ModifierKey string
	SourceNamespace, Backup, Modifier              string
	Selector                                       object
	Bytes                                          uint64
}

// Each replay qualifies its source and Pod modifier before constructing the
// common isolated destination. The source's claim and volumes are excluded.
func newFilesystemReplayManifests(s filesystemReplaySpec) filesystemReplayManifests {
	labels := object{s.OwnerLabel: s.Run, "velero.io/exclude-from-backup": "true"}
	metadata := func(name, ns string) object {
		return object{"name": name, "namespace": ns, "labels": labels}
	}
	modifierName := s.Namespace + "-modifiers"
	minimumGiB := (s.Bytes+recoveryGiB-1)/recoveryGiB + 2
	return filesystemReplayManifests{
		namespace: object{"apiVersion": "v1", "kind": "Namespace", "metadata": object{"name": s.Namespace, "labels": object{
			s.OwnerLabel: s.Run, "velero.io/exclude-from-backup": "true",
			"pod-security.kubernetes.io/enforce": "restricted", "pod-security.kubernetes.io/enforce-version": "latest",
		}}},
		network: object{"apiVersion": "cilium.io/v2", "kind": "CiliumNetworkPolicy", "metadata": metadata(s.Namespace, s.Namespace),
			"spec": object{"endpointSelector": object{}, "ingressDeny": []any{object{"fromEntities": []any{"all"}}},
				"egressDeny": []any{object{"toEntities": []any{"all"}}}}},
		claim: object{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": metadata(s.Claim, s.Namespace),
			"spec": object{"accessModes": []any{"ReadWriteOnce"}, "volumeMode": "Filesystem", "storageClassName": "longhorn-v2",
				"resources": object{"requests": object{"storage": fmt.Sprintf("%dGi", minimumGiB)}}}},
		modifiers: object{"apiVersion": "v1", "kind": "ConfigMap", "metadata": metadata(modifierName, "velero"),
			"immutable": true, "data": object{s.ModifierKey: s.Modifier}},
		restore: object{"apiVersion": "velero.io/v1", "kind": "Restore", "metadata": metadata(s.Namespace, "velero"),
			"spec": object{"backupName": s.Backup, "includedNamespaces": []any{s.SourceNamespace},
				"namespaceMapping": object{s.SourceNamespace: s.Namespace}, "includedResources": []any{"pods"},
				"excludedResources": []any{"persistentvolumes", "persistentvolumeclaims"}, "restorePVs": false,
				"includeClusterResources": false, "existingResourcePolicy": "none", "itemOperationTimeout": "70m0s",
				"labelSelector": s.Selector, "resourceModifier": object{"kind": "ConfigMap", "name": modifierName}}},
	}
}

// Retain the restore UID supplied by Velero but replace the executable PodSpec
// and remove archived ownership before admitting the isolated replay Pod.
func filesystemReplayPodModifier(namespace, name string, selector, labels, podSpec object) (string, error) {
	spec, err := json.Marshal(podSpec)
	if err != nil {
		return "", err
	}
	labelJSON, err := json.Marshal(labels)
	if err != nil {
		return "", err
	}
	patches := []object{
		{"operation": "test", "path": "/spec/initContainers/0/name", "value": "restore-wait"},
		{"operation": "test", "path": "/spec/initContainers/0/command", "value": `["/velero-restore-helper"]`},
		{"operation": "copy", "from": "/spec/initContainers/0/args", "path": "/restoreArguments"},
		{"operation": "replace", "path": "/spec", "value": string(spec)},
		{"operation": "move", "from": "/restoreArguments", "path": "/spec/initContainers/0/args"},
		{"operation": "add", "path": "/metadata/labels", "value": string(labelJSON)},
		{"operation": "add", "path": "/metadata/annotations", "value": "{}"},
		{"operation": "add", "path": "/metadata/ownerReferences", "value": "[]"},
		{"operation": "add", "path": "/metadata/finalizers", "value": "[]"},
	}
	config, err := json.Marshal(object{"version": "v1", "resourceModifierRules": []any{object{
		"conditions": object{"groupResource": "pods", "resourceNameRegex": "^" + regexp.QuoteMeta(name) + "$",
			"namespaces": []any{namespace}, "labelSelector": selector},
		"patches": patches,
	}}})
	return string(config), err
}
