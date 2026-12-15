package main

import (
	"encoding/json"
	"regexp"
	"strings"

	"github.com/devantler-tech/platform/internal/namespaceinventory"
)

const (
	corootPrometheusReplayPrefix = namespaceinventory.CorootPrometheusReplayNamespacePrefix
	corootPrometheusReplayClaim  = "restored-data"
	corootPrometheusReplayOwner  = "storage.platform.devantler.tech/prometheus-recovery"
)

var corootPrometheusArchivedPod = regexp.MustCompile(`^coroot-prometheus-([a-z0-9]{1,10})-[a-z0-9]{5}$`)

func corootPrometheusOffsiteAssets(run string, source corootPrometheusOffsiteArchive, helper string) (filesystemReplayManifests, error) {
	var zero filesystemReplayManifests
	pod := source.Pod
	parts := corootPrometheusArchivedPod.FindStringSubmatch(pod.Name)
	digest, pinned := strings.CutPrefix(helper, "docker.io/velero/velero@sha256:")
	if !validCanonicalRunID(run) || len(parts) != 2 || !stageResourceMatches(pod, pod.Name, corootPrometheusNamespace) ||
		!source.Backup.valid() || len(source.Backup.Parent.Name) > 63 ||
		!kubeName.MatchString(source.Backup.Parent.Name) || !pinned || !retentionDigest.MatchString(digest) {
		return zero, errCorootPrometheusOffsiteArchive
	}

	namespace := corootPrometheusReplayPrefix + run
	labels := object{corootPrometheusReplayOwner: run, "velero.io/exclude-from-backup": "true"}
	selector := object{"matchLabels": object{
		"app.kubernetes.io/name": corootPrometheusDeployment, "pod-template-hash": parts[1],
	}}
	modifier, err := corootPrometheusOffsitePodModifier(pod.Name, selector, labels, helper)
	if err != nil {
		return zero, err
	}
	return newFilesystemReplayManifests(filesystemReplaySpec{
		Namespace: namespace, OwnerLabel: corootPrometheusReplayOwner, Run: run, Claim: corootPrometheusReplayClaim,
		ModifierKey: "prometheus-restore.json", SourceNamespace: corootPrometheusNamespace, Backup: source.Backup.Parent.Name,
		Modifier: modifier, Selector: selector, Bytes: source.Backup.Bytes,
	}), nil
}

func corootPrometheusOffsitePodModifier(name string, selector, labels object, helper string) (string, error) {
	spec, err := json.Marshal(corootPrometheusOffsiteTransferSpec(helper))
	if err != nil {
		return "", err
	}
	labelJSON, err := json.Marshal(labels)
	if err != nil {
		return "", err
	}
	// Velero creates restore-wait with the new Restore UID. Carry only that
	// argument into the replacement spec and strip archived Pod metadata.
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
			"namespaces": []any{corootPrometheusNamespace}, "labelSelector": selector},
		"patches": patches,
	}}})
	return string(config), err
}

func corootPrometheusOffsiteTransferSpec(helper string) object {
	init := openBaoVolumeContainer("restore-wait", []any{"/velero-restore-helper"},
		[]any{object{"name": "data", "mountPath": "/restores/data"}})
	init["image"] = helper
	reader := openBaoVolumeContainer("prometheus", nil, []any{object{"name": "data", "mountPath": "/data"}})
	delete(reader, "command")
	reader["image"] = corootPrometheusImage
	reader["args"] = []any{
		"--config.file=/dev/null", "--storage.tsdb.path=/data", "--web.listen-address=127.0.0.1:9090",
	}
	reader["resources"] = object{
		"requests": object{"cpu": "100m", "memory": "512Mi"},
		"limits":   object{"cpu": "2", "memory": "2Gi"},
	}
	return object{"restartPolicy": "Never", "automountServiceAccountToken": false, "enableServiceLinks": false,
		"activeDeadlineSeconds": float64(5400), "nodeSelector": object{"kubernetes.io/os": "linux", "kubernetes.io/arch": "amd64"},
		"securityContext": object{"runAsNonRoot": true, "runAsUser": float64(65534), "runAsGroup": float64(65534),
			"fsGroup": float64(65534), "fsGroupChangePolicy": "OnRootMismatch", "seccompProfile": object{"type": "RuntimeDefault"}},
		"containers": []any{reader}, "initContainers": []any{init},
		"volumes": []any{object{"name": "data", "persistentVolumeClaim": object{"claimName": corootPrometheusReplayClaim}}}}
}
