package main

import (
	"strings"

	"github.com/devantler-tech/platform/internal/namespaceinventory"
)

const (
	actualBudgetReplayNamespacePrefix = namespaceinventory.ActualBudgetOffsiteReplayNamespacePrefix
	actualBudgetReplayClaim           = "restored-data"
	actualBudgetReplayOwner           = "storage.platform.devantler.tech/actual-budget-replay"
)

func (a actualBudgetOffsiteObservation) replayAssets(run, helper string) (filesystemReplayManifests, error) {
	assets, err := actualBudgetOffsiteReplayAssets(run, a.Archived, a.Backup, helper)
	if err != nil || a.BackupSchedule == "" {
		return assets, err
	}
	if !kubeName.MatchString(a.BackupSchedule) || len(a.BackupSchedule) > 63 {
		return filesystemReplayManifests{}, errActualBudgetOffsiteSource
	}
	valueObject(assets.restore, "metadata")["annotations"] = object{filesystemReplaySchedule: a.BackupSchedule}
	return assets, nil
}

func actualBudgetOffsiteReplayAssets(run string, archived actualBudgetArchivedPod, backup rustFSBackupReceipt, helper string) (filesystemReplayManifests, error) {
	var zero filesystemReplayManifests
	parts := actualBudgetArchivedPodName.FindStringSubmatch(archived.Pod.Name)
	digest, pinned := strings.CutPrefix(helper, "docker.io/velero/velero@sha256:")
	if !validCanonicalRunID(run) || len(parts) != 3 || parts[2] != archived.TemplateHash ||
		!stageResourceMatches(archived.Pod, archived.Pod.Name, actualBudgetNamespace) ||
		!stageResourceMatches(archived.ReplicaSet, parts[1], actualBudgetNamespace) ||
		!backup.valid() || len(backup.Parent.Name) > 63 || !kubeName.MatchString(backup.Parent.Name) ||
		!pinned || !retentionDigest.MatchString(digest) {
		return zero, errActualBudgetOffsiteSource
	}
	selector := object{"matchLabels": object{
		"app.kubernetes.io/instance": actualBudgetNamespace,
		"app.kubernetes.io/name":     "actualbudget",
		"pod-template-hash":          archived.TemplateHash,
	}}
	labels := object{actualBudgetReplayOwner: run, "velero.io/exclude-from-backup": "true"}
	spec := actualBudgetOffsiteReplayPodSpec(helper)
	modifier, err := filesystemReplayPodModifier(actualBudgetNamespace, archived.Pod.Name, selector, labels, spec)
	if err != nil {
		return zero, err
	}
	return newFilesystemReplayManifests(filesystemReplaySpec{
		Namespace: actualBudgetReplayNamespacePrefix + run, OwnerLabel: actualBudgetReplayOwner, Run: run,
		Claim: actualBudgetReplayClaim, ModifierKey: "actual-budget-restore.json",
		SourceNamespace: actualBudgetNamespace, Backup: backup.Parent.Name,
		Modifier: modifier, Selector: selector, Bytes: backup.Bytes,
	}), nil
}

const actualBudgetOffsiteProofCode = actualBudgetProofCodeStart + "  setInterval(() => {}, 240000);\n" + actualBudgetProofCodeEnd

func actualBudgetOffsiteReplayPodSpec(helper string) object {
	pod := actualBudgetProofPod("", "")
	spec := valueObject(pod, "spec")
	verifier := spec["containers"].([]any)[0].(object)
	// Keep the verified process available for identity readback and controlled
	// detachment. Kubernetes enforces the replay Pod's active deadline.
	verifier["command"] = []any{"node", "-e", actualBudgetOffsiteProofCode}
	dataMount := verifier["volumeMounts"].([]any)[0].(object)
	// Velero restores the original named volume. Only its helper can write to
	// the isolated destination. The content verifier mounts it read-only.
	dataMount["name"] = "data"
	delete(verifier, "env")
	spec["volumes"] = []any{
		object{"name": "data", "persistentVolumeClaim": object{"claimName": actualBudgetReplayClaim}},
		object{"name": "check-tmp", "emptyDir": object{"sizeLimit": "160Mi"}},
	}
	init := openBaoVolumeContainer("restore-wait", []any{"/velero-restore-helper"},
		[]any{object{"name": "data", "mountPath": "/restores/data"}})
	init["image"] = helper
	spec["initContainers"] = []any{init}
	spec["activeDeadlineSeconds"] = float64(5400)
	spec["enableServiceLinks"] = false
	spec["nodeSelector"] = object{"kubernetes.io/os": "linux", "kubernetes.io/arch": "amd64"}
	return spec
}
