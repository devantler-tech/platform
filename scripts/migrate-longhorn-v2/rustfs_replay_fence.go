package main

import (
	"encoding/json"
	"strconv"
)

const rustFSReplayDeny = "Only the isolated RustFS archive transfer and recovery reader may start."

func rustFSReplayFence(run string, scope rustFSReplayScope, helper, executor string) (object, object, error) {
	if !validCorootKeeperFenceUser(executor) || executor == openBaoAuditVeleroActor {
		return nil, nil, errRustFSReplayScope
	}
	assets, err := rustFSReplayAssets(run, scope, helper)
	if err != nil {
		return nil, nil, err
	}
	namespace := text(assets.namespace, "metadata", "name")
	quote := strconv.Quote
	owner := `request.operation == "CREATE" && has(object.metadata.labels) &&
		object.metadata.labels[` + quote(rustFSReplayOwner) + `] == ` + quote(run) + ` &&
		object.metadata.labels["velero.io/exclude-from-backup"] == "true" &&
		(!has(object.metadata.ownerReferences) || size(object.metadata.ownerReferences) == 0) &&
		(!has(object.metadata.finalizers) || size(object.metadata.finalizers) == 0) &&
		(!has(object.metadata.annotations) || object.metadata.annotations.all(k,
			!k.startsWith("pre.hook.restore.velero.io/") && !k.startsWith("post.hook.restore.velero.io/")))`
	const pod = `object.spec.automountServiceAccountToken == false && object.spec.enableServiceLinks == false &&
		object.spec.restartPolicy == "Never" && object.spec.serviceAccountName == "default" &&
		!has(object.spec.nodeName) && !has(object.spec.runtimeClassName) &&
		object.spec.nodeSelector["kubernetes.io/os"] == "linux" && object.spec.nodeSelector["kubernetes.io/arch"] == "amd64" &&
		(!has(object.spec.hostNetwork) || !object.spec.hostNetwork) && (!has(object.spec.hostPID) || !object.spec.hostPID) &&
		(!has(object.spec.hostIPC) || !object.spec.hostIPC) && (!has(object.spec.ephemeralContainers) || size(object.spec.ephemeralContainers) == 0) &&
		object.spec.securityContext.runAsNonRoot && object.spec.securityContext.runAsUser == 10001 &&
		object.spec.securityContext.runAsGroup == 10001 && object.spec.securityContext.fsGroup == 10001 &&
		object.spec.securityContext.fsGroupChangePolicy == "OnRootMismatch" && object.spec.securityContext.seccompProfile.type == "RuntimeDefault" &&
		size(object.spec.containers) == 1 && object.spec.volumes[0].name == "data" &&
		object.spec.volumes[0].persistentVolumeClaim.claimName == "` + rustFSReplayClaim + `" &&
		(!has(object.spec.volumes[0].persistentVolumeClaim.readOnly) || !object.spec.volumes[0].persistentVolumeClaim.readOnly)`
	const lockedContainer = `c.securityContext.runAsNonRoot && c.securityContext.allowPrivilegeEscalation == false &&
		c.securityContext.readOnlyRootFilesystem && (!has(c.securityContext.privileged) || !c.securityContext.privileged) &&
		!has(c.securityContext.runAsUser) && !has(c.securityContext.runAsGroup) && !has(c.securityContext.procMount) &&
		c.securityContext.capabilities.drop == ["ALL"] && (!has(c.securityContext.capabilities.add) || size(c.securityContext.capabilities.add) == 0) &&
		!has(c.envFrom) && !has(c.lifecycle) && !has(c.volumeDevices) && !has(c.ports) && !has(c.restartPolicy) &&
		(!has(c.stdin) || !c.stdin) && (!has(c.tty) || !c.tty) &&
		!has(c.livenessProbe) && !has(c.readinessProbe) && !has(c.startupProbe) &&
		c.volumeMounts.all(m, !has(m.subPath) && !has(m.subPathExpr) && !has(m.mountPropagation))`
	receiptCommand, err := json.Marshal([]string{"bash", "-ec", rustFSReplayReceiptCommand})
	if err != nil {
		return nil, nil, err
	}
	transfer := `request.userInfo.username == ` + quote(openBaoAuditVeleroActor) + ` &&
		object.metadata.name == ` + quote(scope.Pod.Name) + ` &&
		object.metadata.labels["velero.io/backup-name"] == ` + quote(scope.Backup.Parent.Name) + ` &&
		object.metadata.labels["velero.io/restore-name"] == ` + quote(namespace) + ` &&
		object.spec.activeDeadlineSeconds == 5400 && size(object.spec.volumes) == 1 &&
		size(object.spec.initContainers) == 1 && object.spec.initContainers.all(c,
			c.name == "restore-wait" && c.image == ` + quote(helper) + ` &&
			c.command == ["/velero-restore-helper"] && size(c.args) == 1 &&
			c.args[0].matches("^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$") &&
			!has(c.env) && size(c.volumeMounts) == 1 && c.volumeMounts[0].name == "data" &&
			c.volumeMounts[0].mountPath == "/restores/data" && (` + lockedContainer + `)) &&
		object.spec.containers.all(c, c.name == "verify" && c.image == ` + quote(openBaoCopyImage) + ` &&
			c.command == ` + string(receiptCommand) + ` && !has(c.args) && !has(c.env) &&
			size(c.volumeMounts) == 1 && c.volumeMounts[0].name == "data" &&
			c.volumeMounts[0].mountPath == "/data-restored" && c.volumeMounts[0].readOnly && (` + lockedContainer + `))`
	application := `request.userInfo.username == ` + quote(executor) + ` &&
		object.metadata.name == ` + quote(rustFSReplayApp) + ` &&
		object.spec.activeDeadlineSeconds == 1800 &&
		(!has(object.spec.initContainers) || size(object.spec.initContainers) == 0) &&
		size(object.spec.volumes) == 2 && object.spec.volumes[1].name == "runtime" &&
		has(object.spec.volumes[1].emptyDir) &&
		object.spec.containers.all(c, c.name == "rustfs" && c.image == ` + quote(rustFSImage) + ` &&
			!has(c.command) && !has(c.args) && size(c.volumeMounts) == 2 &&
			c.volumeMounts[0].name == "data" && c.volumeMounts[0].mountPath == "/data" &&
			c.volumeMounts[1].name == "runtime" && c.volumeMounts[1].mountPath == "/tmp" &&
			size(c.env) == 6 &&
			c.env.exists(e, e.name == "RUSTFS_ADDRESS" && e.value == "127.0.0.1:9000" && !has(e.valueFrom)) &&
			c.env.exists(e, e.name == "RUSTFS_CONSOLE_ENABLE" && e.value == "false" && !has(e.valueFrom)) &&
			c.env.exists(e, e.name == "RUSTFS_VOLUMES" && e.value == "/data" && !has(e.valueFrom)) &&
			c.env.exists(e, e.name == "RUSTFS_OBS_LOG_DIRECTORY" && e.value == "/tmp" && !has(e.valueFrom)) &&
			["RUSTFS_ACCESS_KEY", "RUSTFS_SECRET_KEY"].all(k, c.env.exists(e, e.name == k && !has(e.value) &&
				e.valueFrom.secretKeyRef.name == "` + rustFSReplaySecret + `" && e.valueFrom.secretKeyRef.key == k &&
				(!has(e.valueFrom.secretKeyRef.optional) || !e.valueFrom.secretKeyRef.optional))) && (` + lockedContainer + `))`
	metadata := func() object {
		return object{"name": namespace, "labels": object{rustFSReplayOwner: run}}
	}
	checks := make([]any, 0, 3)
	for _, expression := range []string{owner, pod, `object.metadata.name == ` + quote(rustFSReplayApp) + ` ? (` + application + `) : (` + transfer + `)`} {
		checks = append(checks, object{"expression": expression, "message": rustFSReplayDeny, "reason": "Forbidden"})
	}
	policy := object{"apiVersion": benchmarkAdmissionAPI, "kind": "ValidatingAdmissionPolicy", "metadata": metadata(),
		"spec": object{"failurePolicy": "Fail", "matchConstraints": object{"matchPolicy": "Exact",
			"namespaceSelector": object{}, "objectSelector": object{}, "resourceRules": []any{object{
				"apiGroups": []any{""}, "apiVersions": []any{"v1"}, "operations": []any{"CREATE", "UPDATE"},
				"scope": "Namespaced", "resources": []any{"pods", "pods/ephemeralcontainers"},
			}}},
			"matchConditions": []any{object{"name": "isolated-rustfs-recovery", "expression": "request.namespace == " + quote(namespace)}},
			"validations":     checks}}
	binding := object{"apiVersion": benchmarkAdmissionAPI, "kind": "ValidatingAdmissionPolicyBinding", "metadata": metadata(),
		"spec": object{"policyName": namespace, "validationActions": []any{"Deny"}}}
	return policy, binding, nil
}
