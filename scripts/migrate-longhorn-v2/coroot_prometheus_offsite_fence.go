package main

import (
	"encoding/json"
	"strconv"
)

const corootPrometheusReplayDenied = "only the isolated Prometheus archive reader may start"

func corootPrometheusReplayFence(run string, source corootPrometheusOffsiteArchive, helper, executor string) (object, error) {
	if !validCorootKeeperFenceUser(executor) || executor == openBaoAuditVeleroActor {
		return nil, errCorootPrometheusOffsiteArchive
	}
	assets, err := corootPrometheusOffsiteAssets(run, source, helper)
	if err != nil {
		return nil, err
	}
	namespace := text(assets.namespace, "metadata", "name")
	podSpec := corootPrometheusOffsiteTransferSpec(helper)
	container := value(podSpec, "containers").([]any)[0].(object)
	args, err := json.Marshal(value(container, "args"))
	if err != nil {
		return nil, err
	}
	identity := `request.operation == "CREATE" &&
		(request.userInfo.username == ` + strconv.Quote(openBaoAuditVeleroActor) + ` ||
		(has(request.dryRun) && request.dryRun && request.userInfo.username == ` + strconv.Quote(executor) + `)) &&
		object.metadata.name == ` + strconv.Quote(source.Pod.Name) + ` &&
		object.metadata.labels["` + corootPrometheusReplayOwner + `"] == ` + strconv.Quote(run) + ` &&
		object.metadata.labels["velero.io/backup-name"] == ` + strconv.Quote(source.Backup.Parent.Name) + ` &&
		object.metadata.labels["velero.io/restore-name"] == ` + strconv.Quote(namespace) + ` &&
		object.metadata.labels["velero.io/exclude-from-backup"] == "true" &&
		(!has(object.metadata.ownerReferences) || size(object.metadata.ownerReferences) == 0)`
	pod := `object.spec.automountServiceAccountToken == false && object.spec.enableServiceLinks == false &&
		object.spec.restartPolicy == "Never" && object.spec.activeDeadlineSeconds == 5400 &&
		object.spec.serviceAccountName == "default" && !has(object.spec.nodeName) &&
		object.spec.nodeSelector["kubernetes.io/os"] == "linux" && object.spec.nodeSelector["kubernetes.io/arch"] == "amd64" &&
		(!has(object.spec.hostNetwork) || !object.spec.hostNetwork) &&
		(!has(object.spec.hostPID) || !object.spec.hostPID) && (!has(object.spec.hostIPC) || !object.spec.hostIPC) &&
		(!has(object.spec.ephemeralContainers) || size(object.spec.ephemeralContainers) == 0) &&
		object.spec.securityContext.runAsUser == 65534 && object.spec.securityContext.runAsGroup == 65534 &&
		object.spec.securityContext.runAsNonRoot && object.spec.securityContext.seccompProfile.type == "RuntimeDefault" &&
		object.spec.securityContext.fsGroup == 65534 && object.spec.securityContext.fsGroupChangePolicy == "OnRootMismatch" &&
		size(object.spec.volumes) == 1 && object.spec.volumes[0].name == "data" &&
		object.spec.volumes[0].persistentVolumeClaim.claimName == "` + corootPrometheusReplayClaim + `"`
	mount := `size(c.volumeMounts) == 1 && c.volumeMounts[0].name == "data"`
	image := strconv.Quote(corootPrometheusImage)
	reader := `size(object.spec.containers) == 1 && object.spec.containers.all(c,
		c.name == "prometheus" && c.image == ` + image + ` && (!has(c.command) || size(c.command) == 0) &&
		c.args == ` + string(args) + ` && ` + mount + ` && c.volumeMounts[0].mountPath == "/data" &&
		(` + filesystemReplayRestrictedContainer + `))`
	init := `size(object.spec.initContainers) == 1 && object.spec.initContainers.all(c,
		c.name == "restore-wait" && c.image == ` + strconv.Quote(helper) + ` && c.command == ["/velero-restore-helper"] &&
		size(c.args) == 1 && c.args[0].matches("^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$") &&
		` + mount + ` && c.volumeMounts[0].mountPath == "/restores/data" && (` + filesystemReplayRestrictedContainer + `))`
	checks := make([]any, 0, 4)
	for _, expression := range []string{identity, pod, reader, init} {
		checks = append(checks, object{"expression": expression, "message": corootPrometheusReplayDenied, "reason": "Forbidden"})
	}
	return object{"apiVersion": benchmarkAdmissionAPI, "kind": "ValidatingAdmissionPolicy",
		"metadata": object{"name": namespace, "labels": object{corootPrometheusReplayOwner: run}},
		"spec": object{"failurePolicy": "Fail", "matchConstraints": object{"matchPolicy": "Exact",
			"namespaceSelector": object{}, "objectSelector": object{},
			"resourceRules": []any{object{"apiGroups": []any{""}, "apiVersions": []any{"v1"}, "operations": []any{"CREATE", "UPDATE"},
				"scope": "Namespaced", "resources": []any{"pods", "pods/ephemeralcontainers"}}}},
			"matchConditions": []any{object{"name": "isolated-prometheus-replay", "expression": "request.namespace == " + strconv.Quote(namespace)}},
			"validations":     checks}}, nil
}
