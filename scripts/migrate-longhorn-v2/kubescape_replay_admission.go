package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"time"

	"github.com/devantler-tech/platform/internal/strictjson"
)

const kubescapeReplayDenied = "Only the isolated Kubescape archive verifier may start."

func kubescapeReplayAdmission(run, namespace, pod, backup, helper, verifier, executor, witness string) (object, object) {
	quote := strconv.Quote
	identity := `request.operation == "CREATE" &&
		(request.userInfo.username == ` + quote(openBaoAuditVeleroActor) + ` ||
			(has(request.dryRun) && request.dryRun && request.userInfo.username == ` + quote(executor) + `)) &&
		object.metadata.name == ` + quote(pod) + ` &&
		object.metadata.labels[` + quote(kubescapeReplayOwner) + `] == ` + quote(run) + ` &&
		object.metadata.labels["velero.io/backup-name"] == ` + quote(backup) + ` &&
		object.metadata.labels["velero.io/restore-name"] == ` + quote(namespace) + ` &&
		object.metadata.labels["velero.io/exclude-from-backup"] == "true" &&
		(!has(object.metadata.ownerReferences) || size(object.metadata.ownerReferences) == 0) &&
		(!has(object.metadata.finalizers) || size(object.metadata.finalizers) == 0) &&
		(!has(object.metadata.annotations) || object.metadata.annotations.all(k,
			!k.startsWith("pre.hook.restore.velero.io/") && !k.startsWith("post.hook.restore.velero.io/")))`
	podSpec := `object.spec.automountServiceAccountToken == false && object.spec.enableServiceLinks == false &&
		object.spec.restartPolicy == "Never" && object.spec.activeDeadlineSeconds == 5400 &&
		object.spec.serviceAccountName == "default" && !has(object.spec.nodeName) && !has(object.spec.runtimeClassName) &&
		object.spec.nodeSelector["kubernetes.io/os"] == "linux" && object.spec.nodeSelector["kubernetes.io/arch"] == "amd64" &&
		(!has(object.spec.hostNetwork) || !object.spec.hostNetwork) &&
		(!has(object.spec.hostPID) || !object.spec.hostPID) && (!has(object.spec.hostIPC) || !object.spec.hostIPC) &&
		(!has(object.spec.ephemeralContainers) || size(object.spec.ephemeralContainers) == 0) &&
		object.spec.securityContext.runAsNonRoot &&
		object.spec.securityContext.runAsUser == 65532 && object.spec.securityContext.runAsGroup == 65532 &&
		object.spec.securityContext.fsGroup == 65532 && object.spec.securityContext.fsGroupChangePolicy == "OnRootMismatch" &&
		object.spec.securityContext.seccompProfile.type == "RuntimeDefault" &&
		size(object.spec.volumes) == 3 && object.spec.volumes[0].name == "data" &&
		object.spec.volumes[0].persistentVolumeClaim.claimName == ` + quote(kubescapeReplayClaim) + ` &&
		(!has(object.spec.volumes[0].persistentVolumeClaim.readOnly) || !object.spec.volumes[0].persistentVolumeClaim.readOnly) &&
		object.spec.volumes[1].name == "witness" &&
		object.spec.volumes[1].configMap.name == ` + quote(witness) + ` &&
		(!has(object.spec.volumes[1].configMap.optional) || !object.spec.volumes[1].configMap.optional) &&
		(!has(object.spec.volumes[1].configMap.items) || size(object.spec.volumes[1].configMap.items) == 0) &&
		object.spec.volumes[2].name == "work" &&
		(!has(object.spec.volumes[2].emptyDir.medium) || object.spec.volumes[2].emptyDir.medium == "") &&
		object.spec.volumes[2].emptyDir.sizeLimit == "4Gi"`
	transfer := `size(object.spec.initContainers) == 1 && object.spec.initContainers.all(c,
		c.name == "restore-wait" && c.image == ` + quote(helper) + ` &&
		c.command == ["/velero-restore-helper"] && size(c.args) == 1 &&
		c.args[0].matches("^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$") &&
		size(c.volumeMounts) == 1 && c.volumeMounts[0].name == "data" &&
		c.volumeMounts[0].mountPath == "/restores/data" &&
		(!has(c.volumeMounts[0].readOnly) || !c.volumeMounts[0].readOnly) &&
		(` + filesystemReplayRestrictedContainer + `))`
	reader := `size(object.spec.containers) == 1 && object.spec.containers.all(c,
		c.name == "verify" && c.image == ` + quote(verifier) + ` &&
		c.command == ["/usr/bin/verify-longhorn-replay"] && (!has(c.args) || size(c.args) == 0) &&
		size(c.volumeMounts) == 3 && c.volumeMounts[0].name == "data" &&
		c.volumeMounts[0].mountPath == "/restore" && c.volumeMounts[0].readOnly &&
		c.volumeMounts[1].name == "witness" && c.volumeMounts[1].mountPath == "/witness" && c.volumeMounts[1].readOnly &&
		c.volumeMounts[2].name == "work" && c.volumeMounts[2].mountPath == "/tmp" &&
		(` + filesystemReplayRestrictedContainer + `))`

	checks := make([]any, 0, 4)
	for _, expression := range []string{identity, podSpec, transfer, reader} {
		checks = append(checks, object{"expression": expression,
			"message": kubescapeReplayDenied, "reason": "Forbidden"})
	}
	metadata := func() object {
		return object{"name": namespace, "labels": object{kubescapeReplayOwner: run}}
	}
	policy := object{"apiVersion": benchmarkAdmissionAPI, "kind": "ValidatingAdmissionPolicy", "metadata": metadata(),
		"spec": object{"failurePolicy": "Fail", "matchConstraints": object{"matchPolicy": "Exact",
			"namespaceSelector": object{}, "objectSelector": object{}, "resourceRules": []any{object{
				"apiGroups": []any{""}, "apiVersions": []any{"v1"}, "operations": []any{"CREATE", "UPDATE"},
				"scope": "Namespaced", "resources": []any{"pods", "pods/ephemeralcontainers"},
			}}},
			"matchConditions": []any{object{
				"name": "isolated-kubescape-replay", "expression": "request.namespace == " + quote(namespace),
			}},
			"validations": checks}}
	binding := object{"apiVersion": benchmarkAdmissionAPI, "kind": "ValidatingAdmissionPolicyBinding",
		"metadata": metadata(), "spec": object{"policyName": namespace, "validationActions": []any{"Deny"}}}
	return policy, binding
}

func (a kubescapeReplayAssets) admissionBinding(policyUID string) object {
	binding := benchmarkDenyBinding(text(a.Policy, "metadata", "name"), policyUID)
	valueObject(binding, "metadata")["labels"] = value(a.Binding, "metadata", "labels")
	return binding
}

func proveKubescapeReplayAdmission(ctx context.Context, c client, run, source, originalRun string, plan kubescapeReplayPlan, receipt benchmarkFenceReceipt) error {
	namespace := kubescapeReplayPrefix + run
	archive := plan.Archive.Source
	assets := plan.Assets
	if !validBenchmarkOwner(run, source) ||
		text(assets.Policy, "metadata", "name") != namespace ||
		text(assets.Witness, "metadata", "namespace") != namespace ||
		text(assets.Witness, "metadata", "labels", kubescapeReplayOwner) != run ||
		!kubescapeArchivedPodName.MatchString(archive.Pod.Name) ||
		!isolationUID.MatchString(archive.Backup.Parent.UID) ||
		text(assets.Restore.restore, "spec", "backupName") != archive.Backup.Parent.Name {
		return errKubescapeReplayPreflight
	}
	// No Restore exists yet. The known archive UID supplies the dry-run
	// argument shape. Live readback will require the actual Restore UID.
	placeholder := benchmarkResource{Name: namespace, Namespace: "velero", UID: archive.Backup.Parent.UID}
	probe := func(ctx context.Context, api *http.Client, endpoint *url.URL) error {
		return probeKubescapeReplayAdmission(ctx, api, endpoint, assets, archive.Pod.Name, placeholder)
	}
	return waitReadyWithin(ctx, 75*time.Second, func(ctx context.Context) error {
		return proveReferenceFenceOnServingAPIs(ctx, c, source, originalRun, assets.Policy, receipt, probe)
	})
}

func probeKubescapeReplayAdmission(ctx context.Context, api *http.Client, endpoint *url.URL,
	assets kubescapeReplayAssets, name string, restore benchmarkResource,
) error {
	pod := assets.verifierPod(name, restore)
	path := "/api/v1/namespaces/" + restore.Name + "/pods"
	code, raw, err := benchmarkAdmissionRequest(ctx, api, endpoint, path, http.MethodPost, "application/json", pod)
	var admitted object
	if err != nil || code != http.StatusCreated || strictjson.Validate(raw, nil) != nil ||
		json.Unmarshal(raw, &admitted) != nil || text(admitted, "spec", "serviceAccountName") != "default" ||
		text(admitted, "spec", "nodeName") != "" ||
		!reflect.DeepEqual(value(admitted, "spec", "nodeSelector"), value(pod, "spec", "nodeSelector")) ||
		!matchStorageCopyVolumePodShape(admitted, pod, restore.Name, kubescapeReplayOwner) {
		return errKubescapeReplayReadback
	}
	reader := value(pod, "spec", "containers").([]any)[0].(object)
	value(reader, "volumeMounts").([]any)[0].(object)["readOnly"] = false
	code, raw, err = benchmarkAdmissionRequest(ctx, api, endpoint, path, http.MethodPost, "application/json", pod)
	if err != nil || !benchmarkDenialMatches(code, raw, "", "pods", name, restore.Name, restore.Name, kubescapeReplayDenied) {
		return errKubescapeReplayReadback
	}
	return nil
}
