package main

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"github.com/devantler-tech/platform/internal/namespaceinventory"
)

const (
	kubescapeReplayNamespace = "kubescape"
	kubescapeServingClaim    = "kubescape-storage-v2"
	kubescapeReplayPrefix    = namespaceinventory.KubescapeReplayNamespacePrefix
	kubescapeReplayOwner     = "storage.platform.devantler.tech/kubescape-replay"
	kubescapeReplayClaim     = "restored-data"
	kubescapeReplayImage     = "ghcr.io/devantler-tech/platform-kubescape-storage@sha256:"
)

var (
	errKubescapeReplayAssets = errors.New("Kubescape replay requires a scoped archive and a bounded witness")
	kubescapeArchivedPodName = regexp.MustCompile(`^storage-([a-z0-9]{1,10})-[a-z0-9]{5}$`)
)

type kubescapeReplaySample struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	UID       string `json:"uid"`
	SpecHash  string `json:"specSha256"`
}

type kubescapeReplayAssets struct {
	Restore          filesystemReplayManifests
	Witness          object
	Policy, Binding  object
	helper, verifier string
}

func makeKubescapeReplayAssets(run string, pod benchmarkResource, backup rustFSBackupReceipt,
	helper, verifier, executor string, samples []kubescapeReplaySample,
) (kubescapeReplayAssets, error) {
	var zero kubescapeReplayAssets
	parts := kubescapeArchivedPodName.FindStringSubmatch(pod.Name)
	helperDigest, helperPinned := strings.CutPrefix(helper, "docker.io/velero/velero@sha256:")
	imageDigest, imagePinned := strings.CutPrefix(verifier, kubescapeReplayImage)
	if !validCanonicalRunID(run) || len(parts) != 2 || !stageResourceMatches(pod, pod.Name, kubescapeReplayNamespace) ||
		!backup.valid() || len(backup.Parent.Name) > 63 || !kubeName.MatchString(backup.Parent.Name) ||
		!helperPinned || !retentionDigest.MatchString(helperDigest) ||
		!imagePinned || !retentionDigest.MatchString(imageDigest) || len(samples) == 0 || len(samples) > 8 ||
		!validCorootKeeperFenceUser(executor) || executor == openBaoAuditVeleroActor {
		return zero, errKubescapeReplayAssets
	}
	seen := map[string]bool{}
	for _, sample := range samples {
		key := sample.Namespace + "/" + sample.Name
		if !kubeNamespace.MatchString(sample.Namespace) || len(sample.Namespace) > 63 ||
			!kubeName.MatchString(sample.Name) || len(sample.Name) > 253 || !isolationUID.MatchString(sample.UID) ||
			!retentionDigest.MatchString(sample.SpecHash) || seen[key] {
			return zero, errKubescapeReplayAssets
		}
		seen[key] = true
	}

	namespace := kubescapeReplayPrefix + run
	labels := object{kubescapeReplayOwner: run, "velero.io/exclude-from-backup": "true"}
	selector := object{"matchLabels": object{
		"app.kubernetes.io/component": "storage", "app.kubernetes.io/instance": "kubescape",
		"app.kubernetes.io/name": "kubescape-operator", "pod-template-hash": parts[1],
	}}
	witnessName := namespace + "-witness"
	modifier, err := filesystemReplayPodModifier(kubescapeReplayNamespace, pod.Name, selector, labels,
		kubescapeReplayPodSpec(helper, verifier, witnessName))
	if err != nil {
		return zero, err
	}
	payload, err := json.Marshal(samples)
	if err != nil || len(payload) > 12<<10 {
		return zero, errKubescapeReplayAssets
	}
	policy, binding := kubescapeReplayAdmission(run, namespace, pod.Name, backup.Parent.Name, helper, verifier, executor, witnessName)
	return kubescapeReplayAssets{
		Restore: newFilesystemReplayManifests(filesystemReplaySpec{
			Namespace: namespace, OwnerLabel: kubescapeReplayOwner, Run: run, Claim: kubescapeReplayClaim,
			ModifierKey: "kubescape-restore.json", SourceNamespace: kubescapeReplayNamespace, Backup: backup.Parent.Name,
			Modifier: modifier, Selector: selector, Bytes: backup.Bytes,
		}),
		Witness: object{"apiVersion": "v1", "kind": "ConfigMap", "immutable": true,
			"metadata": object{"namespace": namespace, "name": witnessName, "labels": labels},
			"data":     object{"samples.json": string(payload)}},
		Policy: policy, Binding: binding,
		helper: helper, verifier: verifier,
	}, nil
}

func kubescapeReplayPodSpec(helper, verifier, witness string) object {
	init := openBaoVolumeContainer("restore-wait", []any{"/velero-restore-helper"},
		[]any{object{"name": "data", "mountPath": "/restores/data"}})
	init["image"] = helper
	reader := openBaoVolumeContainer("verify", []any{"/usr/bin/verify-longhorn-replay"}, []any{
		object{"name": "data", "mountPath": "/restore", "readOnly": true},
		object{"name": "witness", "mountPath": "/witness", "readOnly": true},
		object{"name": "work", "mountPath": "/tmp"},
	})
	reader["image"] = verifier
	// SQLite opens only a private shadow copy and its WAL. Its writable
	// workspace is separate from the archive and the projected witness.
	reader["resources"] = object{
		"requests": object{"cpu": "100m", "memory": "128Mi", "ephemeral-storage": "128Mi"},
		"limits":   object{"cpu": "2", "memory": "512Mi", "ephemeral-storage": "5Gi"},
	}
	return object{
		"restartPolicy": "Never", "automountServiceAccountToken": false, "enableServiceLinks": false,
		"activeDeadlineSeconds": float64(5400),
		"nodeSelector":          object{"kubernetes.io/os": "linux", "kubernetes.io/arch": "amd64"},
		"securityContext": object{
			"runAsNonRoot": true, "runAsUser": float64(65532), "runAsGroup": float64(65532),
			"fsGroup": float64(65532), "fsGroupChangePolicy": "OnRootMismatch", "seccompProfile": object{"type": "RuntimeDefault"},
		},
		"containers": []any{reader}, "initContainers": []any{init},
		"volumes": []any{
			object{"name": "data", "persistentVolumeClaim": object{"claimName": kubescapeReplayClaim}},
			object{"name": "witness", "configMap": object{"name": witness, "defaultMode": float64(420)}},
			object{"name": "work", "emptyDir": object{"sizeLimit": "4Gi"}},
		},
	}
}

func (a kubescapeReplayAssets) verifierPod(name string, restore benchmarkResource) object {
	spec := kubescapeReplayPodSpec(a.helper, a.verifier, text(a.Witness, "metadata", "name"))
	value(spec, "initContainers").([]any)[0].(object)["args"] = []any{restore.UID}
	return object{"apiVersion": "v1", "kind": "Pod",
		"metadata": object{"name": name, "namespace": restore.Name, "labels": object{
			kubescapeReplayOwner:            text(a.Witness, "metadata", "labels", kubescapeReplayOwner),
			"velero.io/exclude-from-backup": "true",
			"velero.io/backup-name":         text(a.Restore.restore, "spec", "backupName"),
			"velero.io/restore-name":        restore.Name,
		}},
		"spec": spec}
}
