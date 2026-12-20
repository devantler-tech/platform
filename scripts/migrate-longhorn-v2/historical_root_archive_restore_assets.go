package main

import (
	"encoding/json"
	"reflect"
	"regexp"
	"strings"

	"github.com/devantler-tech/platform/internal/namespaceinventory"
)

const (
	historicalRootRestorePrefix = namespaceinventory.HistoricalRootReplayNamespacePrefix
	historicalRootReplayClaim   = "restored-root"
	historicalRootReplayOwner   = "storage.platform.devantler.tech/historical-root-recovery-run"
)

type historicalRootRestorePlan struct {
	Assets    filesystemReplayManifests
	PodSpec   object
	Isolation storageCopyIsolationScope
}

func historicalRootRestoreAssets(run, source string, archived historicalRootOffsiteArchive, helper string) (historicalRootRestorePlan, error) {
	var zero historicalRootRestorePlan
	helperDigest, pinned := strings.CutPrefix(helper, "docker.io/velero/velero@sha256:")
	if !validBenchmarkOwner(run, source) || run == archived.BackupRun || !archived.Backup.validWithin(historicalRootArchiveBytes) ||
		!validCanonicalRunID(archived.BackupRun) || !archived.Proof.valid() || !pinned || !retentionDigest.MatchString(helperDigest) ||
		!stageResourceMatches(archived.BackupPod, historicalRootBackupReader+"-"+archived.BackupRun, archived.Destination.Assets.scope()) {
		return zero, errHistoricalRootRestore
	}
	namespace := historicalRootRestorePrefix + run
	selector := object{"matchLabels": object{historicalRootBackupLabel: archived.BackupRun}}
	labels := object{historicalRootReplayOwner: run, "velero.io/exclude-from-backup": "true"}
	annotations := object{releasedV1ArchiveOwner: run + ":" + source}
	podSpec := historicalRootRestorePodSpec(helper, archived.Proof)
	modifier, err := historicalRootRestoreModifier(archived.BackupPod, selector, labels, annotations, podSpec)
	if err != nil {
		return zero, errHistoricalRootRestore
	}
	assets := newFilesystemReplayManifests(filesystemReplaySpec{
		Namespace: namespace, OwnerLabel: historicalRootReplayOwner, Run: run, Claim: historicalRootReplayClaim,
		ModifierKey: "historical-root.json", SourceNamespace: archived.BackupPod.Namespace, Backup: archived.Backup.Parent.Name,
		Modifier: modifier, Selector: selector, Bytes: archived.Backup.Bytes,
	})
	valueObject(assets.claim, "spec", "resources", "requests")["storage"] = historicalRootArchiveCapacity
	valueObject(assets.restore, "spec")["itemOperationTimeout"] = "30m0s"
	isolation := storageCopyIsolationScope{Namespace: namespace, Label: historicalRootReplayOwner, Prefix: "lh-root-replay-deny-"}
	assets.network = isolation.denyPolicy(run, source, releasedV1ArchiveOwner)
	return historicalRootRestorePlan{Assets: assets, PodSpec: podSpec, Isolation: isolation}, nil
}

func historicalRootRestorePodSpec(helper string, proof historicalRootArchiveProof) object {
	init := openBaoVolumeContainer("restore-wait", []any{"/velero-restore-helper"},
		[]any{archiveMount("data", "/restores/data", false)})
	init["image"] = helper
	const keepRunning = "\nexec sleep infinity\n"
	reader := openBaoVolumeContainer("archive",
		[]any{"/bin/bash", "-ec", historicalRootArchiveReceiver + keepRunning, "restore-reader", "verify-restored", proof.Binding, proof.Digest},
		[]any{archiveMount("data", "/archive", true)})
	reader["image"] = releasedV1ArchiveImage
	return object{
		"restartPolicy": "Never", "automountServiceAccountToken": false, "enableServiceLinks": false,
		"hostUsers": false, "activeDeadlineSeconds": float64(2700),
		"nodeSelector": object{"kubernetes.io/hostname": historicalRootRestoreWorker},
		"securityContext": object{"runAsNonRoot": true, "runAsUser": float64(26), "runAsGroup": float64(26),
			"fsGroup": float64(26), "fsGroupChangePolicy": "OnRootMismatch", "seccompProfile": object{"type": "RuntimeDefault"}},
		"volumes":        []any{archiveVolume("data", historicalRootReplayClaim, false)},
		"containers":     []any{reader},
		"initContainers": []any{init},
	}
}

func historicalRootRestoreModifier(pod benchmarkResource, selector, labels, annotations, spec object) (string, error) {
	podSpec, err := json.Marshal(spec)
	if err != nil {
		return "", err
	}
	podLabels, err := json.Marshal(labels)
	if err != nil {
		return "", err
	}
	podAnnotations, err := json.Marshal(annotations)
	if err != nil {
		return "", err
	}
	// Preserve only the restore UID argument supplied by Velero. The container
	// commands, mounts and security settings come from the reviewed spec.
	patches := []object{
		{"operation": "test", "path": "/spec/initContainers/0/name", "value": "restore-wait"},
		{"operation": "test", "path": "/spec/initContainers/0/command", "value": `["/velero-restore-helper"]`},
		{"operation": "copy", "from": "/spec/initContainers/0/args", "path": "/restoreArguments"},
		{"operation": "replace", "path": "/spec", "value": string(podSpec)},
		{"operation": "copy", "from": "/restoreArguments", "path": "/spec/containers/0/args"},
		{"operation": "move", "from": "/restoreArguments", "path": "/spec/initContainers/0/args"},
		{"operation": "add", "path": "/metadata/labels", "value": string(podLabels)},
		{"operation": "add", "path": "/metadata/annotations", "value": string(podAnnotations)},
		{"operation": "add", "path": "/metadata/ownerReferences", "value": "[]"},
		{"operation": "add", "path": "/metadata/finalizers", "value": "[]"},
	}
	config, err := json.Marshal(object{"version": "v1", "resourceModifierRules": []any{object{
		"conditions": object{"groupResource": "pods", "resourceNameRegex": "^" + regexp.QuoteMeta(pod.Name) + "$",
			"namespaces": []any{pod.Namespace}, "labelSelector": selector},
		"patches": patches,
	}}})
	return string(config), err
}

func historicalRootRestoreMatches(current, desired object, identity benchmarkResource) bool {
	if !recoveredNativeObject(current, "velero.io/v1", "Restore", "velero") || benchmarkIdentity(current) != identity ||
		identity.Name != text(desired, "metadata", "name") || value(current, "metadata", "ownerReferences") != nil ||
		text(current, "metadata", "labels", historicalRootReplayOwner) != text(desired, "metadata", "labels", historicalRootReplayOwner) {
		return false
	}
	actual, expected := valueObject(current, "spec"), valueObject(desired, "spec")
	if len(actual) != len(expected) {
		return false
	}
	for field, want := range expected {
		if field == "excludedResources" && restoredResourceExclusionsMatch(actual[field], want) {
			continue
		}
		if !reflect.DeepEqual(actual[field], want) {
			return false
		}
	}
	return true
}
