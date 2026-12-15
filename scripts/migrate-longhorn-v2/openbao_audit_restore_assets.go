package main

import (
	"encoding/json"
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

func openBaoAuditRestoreAssets(run string, source openBaoAuditSnapshot, helper string) (filesystemReplayManifests, error) {
	var zero filesystemReplayManifests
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
	modifier, err := openBaoAuditRestoreModifiers(labels, member, helper)
	if err != nil {
		return zero, err
	}
	return newFilesystemReplayManifests(filesystemReplaySpec{
		Namespace: namespace, OwnerLabel: openBaoAuditRestoreOwner, Run: run, Claim: openBaoAuditRestoreClaim,
		ModifierKey: "audit-restore.json", SourceNamespace: openBaoNamespace, Backup: source.Backup.Name, Modifier: modifier,
		Selector: object{"matchLabels": object{openBaoAuditPodLabel: member}}, Bytes: source.Bytes,
	}), nil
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
