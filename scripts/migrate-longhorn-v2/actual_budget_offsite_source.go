package main

import (
	"errors"
	"regexp"
	"time"
)

const (
	actualBudgetDeployment = "actual-budget-actualbudget"
	actualBudgetV2Claim    = "actual-budget-data-v2"
)

var (
	actualBudgetArchivedPodName  = regexp.MustCompile(`^(actual-budget-actualbudget-([a-z0-9]{6,10}))-[a-z0-9]{5}$`)
	errActualBudgetOffsiteSource = errors.New("the Actual Budget V2 archive source is unverified")
)

type actualBudgetArchivedPod struct {
	Pod, ReplicaSet benchmarkResource
	TemplateHash    string
}

// Bind the archived Pod to the live V2 claim and the Deployment's retained
// ReplicaSet. The archived Pod can differ from the current serving Pod after a
// rollout. Its UID comes from Velero's qualified volume transfer.
func bindActualBudgetArchivedPod(claim, deployment, transfer object, replicas []object) (actualBudgetArchivedPod, error) {
	var zero actualBudgetArchivedPod
	claimID := benchmarkIdentity(claim)
	deploymentID := benchmarkIdentity(deployment)
	if !recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", actualBudgetNamespace) ||
		claimID.Name != actualBudgetV2Claim || text(claim, "status", "phase") != "Bound" ||
		text(claim, "spec", "storageClassName") != "longhorn-v2" ||
		!recoveredNativeObject(deployment, "apps/v1", "Deployment", actualBudgetNamespace) ||
		deploymentID.Name != actualBudgetDeployment || !actualBudgetArchiveTemplate(valueObject(deployment, "spec", "template")) ||
		!recoveredNativeObject(transfer, "velero.io/v1", "PodVolumeBackup", "velero") ||
		text(transfer, "spec", "volume") != "data" || text(transfer, "metadata", "labels", "velero.io/pvc-uid") != claimID.UID ||
		text(transfer, "metadata", "annotations", "velero.io/pvc-name") != claimID.Name {
		return zero, errActualBudgetOffsiteSource
	}
	pod := valueObject(transfer, "spec", "pod")
	podID := benchmarkResource{
		Name: text(pod, "name"), Namespace: text(pod, "namespace"), UID: text(pod, "uid"),
	}
	parts := actualBudgetArchivedPodName.FindStringSubmatch(podID.Name)
	if text(pod, "kind") != "Pod" || !stageResourceMatches(podID, podID.Name, actualBudgetNamespace) || len(parts) != 3 {
		return zero, errActualBudgetOffsiteSource
	}
	byName, err := indexed(replicas)
	if err != nil {
		return zero, errActualBudgetOffsiteSource
	}
	replicaSet := byName[parts[1]]
	refs, _ := value(replicaSet, "metadata", "ownerReferences").([]any)
	template := valueObject(replicaSet, "spec", "template")
	if !recoveredNativeObject(replicaSet, "apps/v1", "ReplicaSet", actualBudgetNamespace) || len(refs) != 1 ||
		text(replicaSet, "spec", "selector", "matchLabels", "pod-template-hash") != parts[2] ||
		text(template, "metadata", "labels", "pod-template-hash") != parts[2] || !actualBudgetArchiveTemplate(template) {
		return zero, errActualBudgetOffsiteSource
	}
	ref, _ := refs[0].(object)
	created, creationErr := time.Parse(time.RFC3339, text(replicaSet, "metadata", "creationTimestamp"))
	started, startErr := time.Parse(time.RFC3339, text(transfer, "status", "startTimestamp"))
	if text(ref, "apiVersion") != "apps/v1" || text(ref, "kind") != "Deployment" || value(ref, "controller") != true ||
		text(ref, "name") != deploymentID.Name || text(ref, "uid") != deploymentID.UID ||
		creationErr != nil || startErr != nil || created.After(started) {
		return zero, errActualBudgetOffsiteSource
	}
	return actualBudgetArchivedPod{Pod: podID, ReplicaSet: benchmarkIdentity(replicaSet), TemplateHash: parts[2]}, nil
}

func actualBudgetArchiveTemplate(template object) bool {
	if text(template, "metadata", "labels", "app.kubernetes.io/instance") != actualBudgetNamespace ||
		text(template, "metadata", "labels", "app.kubernetes.io/name") != "actualbudget" {
		return false
	}
	volumes, _ := value(template, "spec", "volumes").([]any)
	claims := 0
	for _, raw := range volumes {
		volume, _ := raw.(object)
		if value(volume, "persistentVolumeClaim") == nil {
			continue
		}
		if text(volume, "name") != "data" || text(volume, "persistentVolumeClaim", "claimName") != actualBudgetV2Claim ||
			value(volume, "persistentVolumeClaim", "readOnly") == true {
			return false
		}
		claims++
	}
	if claims != 1 {
		return false
	}
	containers, _ := value(template, "spec", "containers").([]any)
	mounts := 0
	for _, raw := range containers {
		container, _ := raw.(object)
		if text(container, "name") != "actualbudget" {
			continue
		}
		entries, _ := value(container, "volumeMounts").([]any)
		for _, raw := range entries {
			mount, _ := raw.(object)
			if text(mount, "name") != "data" {
				continue
			}
			if text(mount, "mountPath") != "/data" || value(mount, "readOnly") == true ||
				!absentOrEmptyString(value(mount, "subPath")) || !absentOrEmptyString(value(mount, "subPathExpr")) {
				return false
			}
			mounts++
		}
	}
	return mounts == 1
}
