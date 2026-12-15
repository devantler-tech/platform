package main

import (
	"context"
	"reflect"
	"time"
)

func rustFSReplayRestoreMatches(restore, desired object, owner string, id benchmarkResource) bool {
	if !validCanonicalRunID(owner) || !stageResourceMatches(id, rustFSReplayNamespacePrefix+owner, "velero") ||
		!recoveredNativeObject(restore, "velero.io/v1", "Restore", "velero") || benchmarkIdentity(restore) != id ||
		text(restore, "metadata", "labels", rustFSReplayOwner) != owner ||
		text(restore, "metadata", "labels", "velero.io/exclude-from-backup") != "true" ||
		value(restore, "metadata", "ownerReferences") != nil {
		return false
	}
	actual, expected := valueObject(restore, "spec"), valueObject(desired, "spec")
	if len(expected) == 0 || len(actual) != len(expected) {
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

func rustFSReplayTransferPod(run, helper string, scope rustFSReplayScope, restore benchmarkResource) object {
	podSpec := rustFSReplayRestorePodSpec(helper)
	value(podSpec, "initContainers").([]any)[0].(object)["args"] = []any{restore.UID}
	return object{"apiVersion": "v1", "kind": "Pod",
		"metadata": object{"name": scope.Pod.Name, "namespace": restore.Name,
			"labels": object{rustFSReplayOwner: run, "velero.io/exclude-from-backup": "true",
				"velero.io/backup-name": scope.Backup.Parent.Name, "velero.io/restore-name": restore.Name}},
		"spec": podSpec}
}

func (c client) rustFSReadCompletedReplay(ctx context.Context, run, helper string, scope rustFSReplayScope,
	assets rustFSReplayManifests, restore, pod, claim benchmarkResource) (benchmarkResource, error) {
	var zero benchmarkResource
	namespace := rustFSReplayNamespacePrefix + run
	if !validCanonicalRunID(run) || !stageResourceMatches(restore, namespace, "velero") ||
		!stageResourceMatches(pod, scope.Pod.Name, namespace) || !stageResourceMatches(claim, rustFSReplayClaim, namespace) {
		return zero, errRustFSReplayScope
	}
	current, err := c.get(ctx, "restores.velero.io", "velero", restore.Name, false)
	if err != nil || !rustFSReplayRestoreMatches(current, assets.restore, run, restore) || cleanVeleroResult(current) != nil {
		return zero, errRustFSReplayScope
	}
	transfers, err := c.list(ctx, "podvolumerestores.velero.io", "velero")
	if err != nil {
		return zero, err
	}
	transfer, err := rustFSReplayTransfer(current, pod, claim, scope, transfers)
	if err != nil {
		return zero, err
	}
	recovered, err := c.get(ctx, "pod", namespace, pod.Name, false)
	if err != nil || benchmarkIdentity(recovered) != pod || !recoveredNativeObject(recovered, "v1", "Pod", namespace) ||
		text(recovered, "status", "phase") != "Succeeded" || text(recovered, "spec", "serviceAccountName") != "default" {
		return zero, errRustFSReplayScope
	}
	node := text(recovered, "spec", "nodeName")
	expected, err := c.expectedCopyPodTopology(ctx, recovered, rustFSReplayTransferPod(run, helper, scope, restore), node)
	if err != nil || node == "" || !matchStorageCopyVolumePodShape(recovered, expected, namespace, rustFSReplayOwner) ||
		!rustFSReplayFinishedProcess(recovered, "initContainerStatuses", "restore-wait", helper) ||
		!rustFSReplayFinishedProcess(recovered, "containerStatuses", "verify", openBaoCopyImage) {
		return zero, errRustFSReplayScope
	}
	return transfer, nil
}

func rustFSReplayFinishedProcess(pod object, field, name, image string) bool {
	known, _ := value(pod, "status", field).([]any)
	if len(known) != 1 {
		return false
	}
	status, _ := known[0].(object)
	ended := valueObject(status, "state", "terminated")
	_, err := time.Parse(time.RFC3339, text(ended, "finishedAt"))
	return err == nil && value(ended, "exitCode") == float64(0) && text(ended, "reason") == "Completed" &&
		text(status, "name") == name && value(status, "restartCount") == float64(0) &&
		text(status, "imageID") == image
}
