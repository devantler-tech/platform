package main

import (
	"context"
	"encoding/json"
	"strconv"
)

const actualBudgetOffsiteReplayDenied = "only the isolated Actual Budget archive verifier may start"

// deleteActualBudgetOffsitePod removes the replay Pod without a foreground
// finalizer. Removing that finalizer is an update, which the replay fence denies,
// so the Pod would never finish terminating.
func (c client) deleteActualBudgetOffsitePod(ctx context.Context, source string, pod object) error {
	return c.deleteObservedWithPropagation(ctx, source,
		"/api/v1/namespaces/"+text(pod, "metadata", "namespace")+"/pods/"+text(pod, "metadata", "name"), pod, "Background")
}

func actualBudgetOffsiteReplayFence(run string, archived actualBudgetArchivedPod, backup rustFSBackupReceipt, helper, executor string) (object, error) {
	if !validCorootKeeperFenceUser(executor) || executor == openBaoAuditVeleroActor {
		return nil, errActualBudgetOffsiteSource
	}
	assets, err := actualBudgetOffsiteReplayAssets(run, archived, backup, helper)
	if err != nil {
		return nil, err
	}
	namespace := text(assets.namespace, "metadata", "name")
	command, err := json.Marshal([]any{"node", "-e", actualBudgetOffsiteProofCode})
	if err != nil {
		return nil, err
	}
	identity := `request.operation == "CREATE" &&
		(request.userInfo.username == ` + strconv.Quote(openBaoAuditVeleroActor) + ` ||
		(has(request.dryRun) && request.dryRun && request.userInfo.username == ` + strconv.Quote(executor) + `)) &&
		object.metadata.name == ` + strconv.Quote(archived.Pod.Name) + ` &&
		object.metadata.labels["` + actualBudgetReplayOwner + `"] == ` + strconv.Quote(run) + ` &&
		object.metadata.labels["velero.io/backup-name"] == ` + strconv.Quote(backup.Parent.Name) + ` &&
		object.metadata.labels["velero.io/restore-name"] == ` + strconv.Quote(namespace) + ` &&
		object.metadata.labels["velero.io/exclude-from-backup"] == "true" &&
		(!has(object.metadata.ownerReferences) || size(object.metadata.ownerReferences) == 0) &&
		(!has(object.metadata.finalizers) || size(object.metadata.finalizers) == 0) &&
		(!has(object.metadata.annotations) || object.metadata.annotations.all(a,
			!a.startsWith("pre.hook.restore.velero.io/") && !a.startsWith("post.hook.restore.velero.io/")))`
	pod := `object.spec.automountServiceAccountToken == false && object.spec.enableServiceLinks == false &&
		object.spec.restartPolicy == "Never" && object.spec.activeDeadlineSeconds == 5400 &&
		object.spec.serviceAccountName == "default" && !has(object.spec.nodeName) &&
		object.spec.nodeSelector["kubernetes.io/os"] == "linux" && object.spec.nodeSelector["kubernetes.io/arch"] == "amd64" &&
		object.spec.hostUsers == false && (!has(object.spec.hostNetwork) || !object.spec.hostNetwork) &&
		(!has(object.spec.hostPID) || !object.spec.hostPID) && (!has(object.spec.hostIPC) || !object.spec.hostIPC) &&
		(!has(object.spec.ephemeralContainers) || size(object.spec.ephemeralContainers) == 0) &&
		object.spec.securityContext.runAsUser == 1001 && object.spec.securityContext.runAsGroup == 1001 &&
		object.spec.securityContext.runAsNonRoot && object.spec.securityContext.seccompProfile.type == "RuntimeDefault" &&
		object.spec.securityContext.fsGroup == 1001 && object.spec.securityContext.fsGroupChangePolicy == "OnRootMismatch" &&
		size(object.spec.volumes) == 2 && object.spec.volumes[0].name == "data" &&
		object.spec.volumes[0].persistentVolumeClaim.claimName == "` + actualBudgetReplayClaim + `" &&
		object.spec.volumes[1].name == "check-tmp" && has(object.spec.volumes[1].emptyDir.sizeLimit)`
	reader := `size(object.spec.containers) == 1 && object.spec.containers.all(c,
		c.name == "verify" && c.image == ` + strconv.Quote(actualBudgetProofImage) + ` &&
		c.command == ` + string(command) + ` && (!has(c.args) || size(c.args) == 0) && c.workingDir == "/app" &&
		size(c.volumeMounts) == 2 && c.volumeMounts[0].name == "data" &&
		c.volumeMounts[0].mountPath == "/data" && c.volumeMounts[0].readOnly &&
		c.volumeMounts[1].name == "check-tmp" && c.volumeMounts[1].mountPath == "/tmp" &&
		(` + filesystemReplayRestrictedContainer + `))`
	init := `size(object.spec.initContainers) == 1 && object.spec.initContainers.all(c,
		c.name == "restore-wait" && c.image == ` + strconv.Quote(helper) + ` && c.command == ["/velero-restore-helper"] &&
		size(c.args) == 1 && c.args[0].matches("^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$") &&
		size(c.volumeMounts) == 1 && c.volumeMounts[0].name == "data" && c.volumeMounts[0].mountPath == "/restores/data" &&
		(` + filesystemReplayRestrictedContainer + `))`
	validations := make([]any, 0, 4)
	for _, expression := range []string{identity, pod, reader, init} {
		validations = append(validations, object{
			"expression": expression, "message": actualBudgetOffsiteReplayDenied, "reason": "Forbidden",
		})
	}
	return object{"apiVersion": benchmarkAdmissionAPI, "kind": "ValidatingAdmissionPolicy",
		"metadata": object{"name": namespace, "labels": object{actualBudgetReplayOwner: run}},
		"spec": object{"failurePolicy": "Fail", "matchConstraints": object{"matchPolicy": "Exact",
			"namespaceSelector": object{}, "objectSelector": object{}, "resourceRules": []any{object{
				"apiGroups": []any{""}, "apiVersions": []any{"v1"}, "operations": []any{"CREATE", "UPDATE"},
				"scope": "Namespaced", "resources": []any{"pods", "pods/ephemeralcontainers"},
			}}},
			"matchConditions": []any{object{"name": "isolated-actual-budget-replay", "expression": "request.namespace == " + strconv.Quote(namespace)}},
			"validations":     validations,
		}}, nil
}
