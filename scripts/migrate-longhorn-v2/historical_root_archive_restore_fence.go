package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"time"
)

const historicalRootRestoreDenied = "only the isolated historical snapshot verifier may start"

func historicalRootRestoreFence(plan historicalRootRestorePlan, archived historicalRootOffsiteArchive, run, source, executor string) (object, error) {
	namespace := plan.Isolation.Namespace
	if !validBenchmarkOwner(run, source) || namespace != historicalRootRestorePrefix+run ||
		!validCorootKeeperFenceUser(executor) || executor == openBaoAuditVeleroActor {
		return nil, errHistoricalRootRestore
	}
	reader := value(plan.PodSpec, "containers").([]any)[0].(object)
	init := value(plan.PodSpec, "initContainers").([]any)[0].(object)
	command, err := json.Marshal(value(reader, "command"))
	if err != nil {
		return nil, errHistoricalRootRestore
	}
	identity := `request.operation == "CREATE" &&
		(request.userInfo.username == ` + strconv.Quote(openBaoAuditVeleroActor) + ` ||
		(has(request.dryRun) && request.dryRun && request.userInfo.username == ` + strconv.Quote(executor) + `)) &&
		object.metadata.name == ` + strconv.Quote(archived.BackupPod.Name) + ` &&
		object.metadata.labels["` + historicalRootReplayOwner + `"] == ` + strconv.Quote(run) + ` &&
		object.metadata.labels["velero.io/backup-name"] == ` + strconv.Quote(archived.Backup.Parent.Name) + ` &&
		object.metadata.labels["velero.io/restore-name"] == ` + strconv.Quote(namespace) + ` &&
		object.metadata.labels["velero.io/exclude-from-backup"] == "true" &&
		size(object.metadata.annotations) == 1 &&
		object.metadata.annotations["` + releasedV1ArchiveOwner + `"] == ` + strconv.Quote(run+":"+source) + ` &&
		(!has(object.metadata.ownerReferences) || size(object.metadata.ownerReferences) == 0)`
	pod := `object.spec.automountServiceAccountToken == false && object.spec.enableServiceLinks == false &&
		object.spec.restartPolicy == "Never" && object.spec.activeDeadlineSeconds == 2700 &&
		object.spec.serviceAccountName == "default" && !has(object.spec.nodeName) &&
		has(object.spec.hostUsers) && !object.spec.hostUsers &&
		size(object.spec.nodeSelector) == 1 && object.spec.nodeSelector["kubernetes.io/hostname"] == ` + strconv.Quote(historicalRootRestoreWorker) + ` &&
		(!has(object.spec.hostNetwork) || !object.spec.hostNetwork) &&
		(!has(object.spec.hostPID) || !object.spec.hostPID) && (!has(object.spec.hostIPC) || !object.spec.hostIPC) &&
		(!has(object.spec.ephemeralContainers) || size(object.spec.ephemeralContainers) == 0) &&
		object.spec.securityContext.runAsUser == 26 && object.spec.securityContext.runAsGroup == 26 &&
		object.spec.securityContext.runAsNonRoot && object.spec.securityContext.seccompProfile.type == "RuntimeDefault" &&
		object.spec.securityContext.fsGroup == 26 && object.spec.securityContext.fsGroupChangePolicy == "OnRootMismatch" &&
		size(object.spec.volumes) == 1 && object.spec.volumes[0].name == "data" &&
		object.spec.volumes[0].persistentVolumeClaim.claimName == "` + historicalRootReplayClaim + `" &&
		(!has(object.spec.volumes[0].persistentVolumeClaim.readOnly) || !object.spec.volumes[0].persistentVolumeClaim.readOnly)`
	mount := `size(c.volumeMounts) == 1 && c.volumeMounts[0].name == "data"`
	readerRule := `size(object.spec.initContainers) == 1 && size(object.spec.containers) == 1 && object.spec.containers.all(c,
		c.name == "archive" && c.image == ` + strconv.Quote(text(reader, "image")) + ` &&
		c.command == ` + string(command) + ` && c.args == object.spec.initContainers[0].args &&
		` + mount + ` && c.volumeMounts[0].mountPath == "/archive" && c.volumeMounts[0].readOnly &&
		(` + filesystemReplayRestrictedContainer + `))`
	initRule := `size(object.spec.initContainers) == 1 && object.spec.initContainers.all(c,
		c.name == "restore-wait" && c.image == ` + strconv.Quote(text(init, "image")) + ` && c.command == ["/velero-restore-helper"] &&
		size(c.args) == 1 && c.args[0].matches("^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$") &&
		` + mount + ` && c.volumeMounts[0].mountPath == "/restores/data" &&
		(!has(c.volumeMounts[0].readOnly) || !c.volumeMounts[0].readOnly) && (` + filesystemReplayRestrictedContainer + `))`
	checks := make([]any, 0, 4)
	for _, expression := range []string{identity, pod, readerRule, initRule} {
		checks = append(checks, object{"expression": expression, "message": historicalRootRestoreDenied, "reason": "Forbidden"})
	}
	return object{"apiVersion": benchmarkAdmissionAPI, "kind": "ValidatingAdmissionPolicy",
		"metadata": object{"name": namespace, "labels": object{historicalRootReplayOwner: run}},
		"spec": object{"failurePolicy": "Fail", "matchConstraints": object{"matchPolicy": "Exact",
			"namespaceSelector": object{}, "objectSelector": object{},
			"resourceRules": []any{object{"apiGroups": []any{""}, "apiVersions": []any{"v1"}, "operations": []any{"CREATE", "UPDATE"},
				"scope": "Namespaced", "resources": []any{"pods", "pods/ephemeralcontainers"}}}},
			"matchConditions": []any{object{"name": "historical-root-replay", "expression": "request.namespace == " + strconv.Quote(namespace)}},
			"validations":     checks}}, nil
}

func historicalRootRestorePod(plan historicalRootRestorePlan, archive historicalRootOffsiteArchive,
	run, source, restoreUID string,
) object {
	pod := object{"apiVersion": "v1", "kind": "Pod", "metadata": object{
		"name": archive.BackupPod.Name, "namespace": plan.Isolation.Namespace,
		"labels": object{historicalRootReplayOwner: run, "velero.io/exclude-from-backup": "true",
			"velero.io/backup-name": archive.Backup.Parent.Name, "velero.io/restore-name": plan.Isolation.Namespace},
		"annotations": object{releasedV1ArchiveOwner: run + ":" + source},
	}}
	helper := text(value(plan.PodSpec, "initContainers").([]any)[0].(object), "image")
	spec := historicalRootRestorePodSpec(helper, archive.Proof)
	value(spec, "initContainers").([]any)[0].(object)["args"] = []any{restoreUID}
	value(spec, "containers").([]any)[0].(object)["args"] = []any{restoreUID}
	pod["spec"] = spec
	return pod
}

func proveHistoricalRootRestoreFence(ctx context.Context, c client, plan historicalRootRestorePlan, archive historicalRootOffsiteArchive,
	run, source string, policy object, receipt benchmarkFenceReceipt,
) error {
	probe := func(ctx context.Context, api *http.Client, endpoint *url.URL) error {
		pod := historicalRootRestorePod(plan, archive, run, source, archive.Backup.Parent.UID)
		path := "/api/v1/namespaces/" + plan.Isolation.Namespace + "/pods"
		code, raw, err := benchmarkAdmissionRequest(ctx, api, endpoint, path, http.MethodPost, "application/json", pod)
		var observed object
		if err != nil || code != http.StatusCreated || json.Unmarshal(raw, &observed) != nil ||
			!matchStorageCopyVolumePodShape(observed, pod, plan.Isolation.Namespace, releasedV1ArchiveOwner) ||
			!reflect.DeepEqual(value(observed, "spec", "nodeSelector"), value(pod, "spec", "nodeSelector")) ||
			text(observed, "spec", "serviceAccountName") != "default" {
			return errHistoricalRootRestore
		}
		reader := value(pod, "spec", "containers").([]any)[0].(object)
		value(reader, "volumeMounts").([]any)[0].(object)["readOnly"] = false
		code, raw, err = benchmarkAdmissionRequest(ctx, api, endpoint, path, http.MethodPost, "application/json", pod)
		if err != nil || !benchmarkDenialMatches(code, raw, "", "pods", archive.BackupPod.Name,
			plan.Isolation.Namespace, plan.Isolation.Namespace, historicalRootRestoreDenied) {
			return errHistoricalRootRestore
		}
		return nil
	}
	return waitReadyWithin(ctx, 75*time.Second, func(ctx context.Context) error {
		return proveReferenceFenceOnServingAPIs(ctx, c, source, "", policy, receipt, probe)
	})
}
