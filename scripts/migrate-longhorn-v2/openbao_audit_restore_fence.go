package main

import (
	"encoding/json"
	"strconv"
)

const (
	openBaoAuditRestoreDenied = "only the isolated Velero audit recovery reader or bound read-only comparator may start"
	openBaoAuditVeleroActor   = "system:serviceaccount:velero:velero-server"
)

func openBaoAuditRestoreFence(run string, source openBaoAuditSnapshot, helper, executor string) (object, object, error) {
	if !validCorootKeeperFenceUser(executor) || executor == openBaoAuditVeleroActor {
		return nil, nil, errOpenBaoAuditArchive
	}
	assets, err := openBaoAuditRestoreAssets(run, source, helper)
	if err != nil {
		return nil, nil, err
	}
	namespace := text(assets.namespace, "metadata", "name")
	command, err := json.Marshal([]string{"bash", "-ec", openBaoAuditRestoreRead})
	if err != nil {
		return nil, nil, err
	}
	metadataFence := `request.operation == "CREATE" &&
		object.metadata.labels["` + openBaoAuditRestoreOwner + `"] == ` + strconv.Quote(run) + ` &&
		(!has(object.metadata.ownerReferences) || size(object.metadata.ownerReferences) == 0)`
	identity := `request.userInfo.username == ` + strconv.Quote(openBaoAuditVeleroActor) + ` &&
		object.metadata.name == ` + strconv.Quote(source.Pod.Name) + ` &&
		object.metadata.labels["velero.io/backup-name"] == ` + strconv.Quote(source.Backup.Name) + ` &&
		object.metadata.labels["velero.io/restore-name"] == ` + strconv.Quote(namespace)
	const commonPod = `object.spec.automountServiceAccountToken == false && object.spec.enableServiceLinks == false &&
		object.spec.restartPolicy == "Never" &&
		object.spec.serviceAccountName == "default" && !has(object.spec.nodeName) &&
		object.spec.nodeSelector["kubernetes.io/os"] == "linux" && object.spec.nodeSelector["kubernetes.io/arch"] == "amd64" &&
		(!has(object.spec.hostNetwork) || !object.spec.hostNetwork) &&
		(!has(object.spec.hostPID) || !object.spec.hostPID) && (!has(object.spec.hostIPC) || !object.spec.hostIPC) &&
		(!has(object.spec.ephemeralContainers) || size(object.spec.ephemeralContainers) == 0) &&
		object.spec.securityContext.runAsUser == 100 && object.spec.securityContext.runAsGroup == 1000 &&
		object.spec.securityContext.runAsNonRoot && object.spec.securityContext.seccompProfile.type == "RuntimeDefault"`
	pod := `object.spec.activeDeadlineSeconds == 5400 && object.spec.securityContext.fsGroup == 1000 &&
		object.spec.securityContext.fsGroupChangePolicy == "OnRootMismatch" &&
		size(object.spec.volumes) == 1 && object.spec.volumes[0].name == "audit" &&
		object.spec.volumes[0].persistentVolumeClaim.claimName == "` + openBaoAuditRestoreClaim + `"`
	const container = `has(c.securityContext) && c.securityContext.allowPrivilegeEscalation == false &&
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
	const auditMount = `size(c.volumeMounts) == 1 && c.volumeMounts[0].name == "audit"`
	reader := `size(object.spec.containers) == 1 && object.spec.containers.all(c,
		c.name == "verify" && c.image == ` + strconv.Quote(openBaoCopyImage) + ` && c.command == ` + string(command) + ` &&
		(!has(c.args) || size(c.args) == 0) && ` + auditMount + ` && c.volumeMounts[0].mountPath == "/audit-restored" &&
		has(c.volumeMounts[0].readOnly) && c.volumeMounts[0].readOnly && (` + container + `))`
	init := `size(object.spec.initContainers) == 1 && object.spec.initContainers.all(c,
		c.name == "restore-wait" && c.image == ` + strconv.Quote(helper) + ` && c.command == ["/velero-restore-helper"] &&
		size(c.args) == 1 && c.args[0].matches("^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$") &&
		` + auditMount + ` && c.volumeMounts[0].mountPath == "/restores/audit" && (` + container + `))`
	comparator, err := openBaoAuditComparatorFence(executor, container)
	if err != nil {
		return nil, nil, err
	}
	compareName := "object.metadata.name == " + strconv.Quote(openBaoAuditCompareName)
	checks := make([]any, 0, 3)
	for _, expression := range []string{metadataFence, commonPod,
		compareName + " ? (" + comparator + ") : (" + identity + " && " + pod + " && " + reader + " && " + init + ")"} {
		checks = append(checks, object{"expression": expression, "message": openBaoAuditRestoreDenied, "reason": "Forbidden"})
	}
	metadata := func() object {
		return object{"name": namespace, "labels": object{openBaoAuditRestoreOwner: run}}
	}
	policy := object{"apiVersion": benchmarkAdmissionAPI, "kind": "ValidatingAdmissionPolicy", "metadata": metadata(),
		"spec": object{"failurePolicy": "Fail", "matchConstraints": object{"matchPolicy": "Exact",
			"namespaceSelector": object{}, "objectSelector": object{},
			"resourceRules": []any{object{"apiGroups": []any{""}, "apiVersions": []any{"v1"}, "operations": []any{"CREATE", "UPDATE"},
				"scope": "Namespaced", "resources": []any{"pods", "pods/ephemeralcontainers"}}}},
			"matchConditions": []any{object{"name": "isolated-openbao-audit", "expression": "request.namespace == " + strconv.Quote(namespace)}},
			"validations":     checks}}
	binding := object{"apiVersion": benchmarkAdmissionAPI, "kind": "ValidatingAdmissionPolicyBinding", "metadata": metadata(),
		"spec": object{"policyName": namespace, "validationActions": []any{"Deny"}}}
	return policy, binding, nil
}

func openBaoAuditComparatorFence(executor, container string) (string, error) {
	command, err := json.Marshal(openBaoAuditCompareCommand())
	if err != nil {
		return "", err
	}
	return `request.userInfo.username == ` + strconv.Quote(executor) + ` &&
		object.metadata.labels["velero.io/exclude-from-backup"] == "true" &&
		object.spec.activeDeadlineSeconds == 3600 && !has(object.spec.securityContext.fsGroup) &&
		!has(object.spec.securityContext.fsGroupChangePolicy) &&
		object.spec.nodeSelector["` + openBaoAuditBaselineWorker + `"] == "true" &&
		(!has(object.spec.initContainers) || size(object.spec.initContainers) == 0) &&
		has(object.spec.volumes) && size(object.spec.volumes) == 2 &&
		object.spec.volumes.all(v, has(v.persistentVolumeClaim) && has(v.persistentVolumeClaim.readOnly) && v.persistentVolumeClaim.readOnly) &&
		object.spec.volumes[0].name == "original" && object.spec.volumes[0].persistentVolumeClaim.claimName == "` + openBaoAuditOriginalClaim + `" &&
		object.spec.volumes[1].name == "restored" && object.spec.volumes[1].persistentVolumeClaim.claimName == "` + openBaoAuditRestoreClaim + `" &&
		size(object.spec.containers) == 1 && object.spec.containers.all(c,
		c.name == "verify" && c.image == ` + strconv.Quote(openBaoCopyImage) + ` && c.command == ` + string(command) + ` &&
		(!has(c.args) || size(c.args) == 0) && has(c.volumeMounts) && size(c.volumeMounts) == 2 &&
		c.volumeMounts.all(m, has(m.readOnly) && m.readOnly) &&
		c.volumeMounts[0].name == "original" && c.volumeMounts[0].mountPath == "/audit-original" &&
		c.volumeMounts[1].name == "restored" && c.volumeMounts[1].mountPath == "/audit-restored" && (` + container + `))`, nil
}
