package main

import (
	"reflect"
	"time"
)

func filesystemReplayRestoreMatches(restore, desired object, id benchmarkResource, ownerLabel, run string) bool {
	if !recoveredNativeObject(restore, "velero.io/v1", "Restore", "velero") || benchmarkIdentity(restore) != id ||
		text(restore, "metadata", "labels", ownerLabel) != run ||
		text(restore, "metadata", "labels", "velero.io/exclude-from-backup") != "true" ||
		value(restore, "metadata", "ownerReferences") != nil {
		return false
	}
	actual, expected := valueObject(restore, "spec"), valueObject(desired, "spec")
	if len(expected) == 0 || len(actual) != len(expected) {
		return false
	}
	for field, want := range expected {
		if field == "excludedResources" {
			if restoredResourceExclusionsMatch(actual[field], want) {
				continue
			}
			// A GET immediately after creation can precede Velero's defaults.
			// A started transfer must already have the exact appended exclusions.
			phase := text(restore, "status", "phase")
			if phase != "" && phase != "New" && phase != "FailedValidation" {
				return false
			}
		}
		if !reflect.DeepEqual(actual[field], want) {
			return false
		}
	}
	return true
}

func filesystemReplayTransfer(restore object, pod, claim benchmarkResource, payload filesystemRestorePayload, transfers []object) benchmarkResource {
	var zero benchmarkResource
	if !recoveredStorageInventory(transfers, "velero.io/v1", "PodVolumeRestore", "velero") {
		return zero
	}
	parent := benchmarkIdentity(restore)
	var selected benchmarkResource
	for _, transfer := range transfers {
		labels, spec := valueObject(transfer, "metadata", "labels"), valueObject(transfer, "spec")
		if !controlledBy(transfer, restore) && text(labels, "velero.io/restore-name") != parent.Name &&
			text(labels, "velero.io/restore-uid") != parent.UID && text(spec, "pod", "uid") != pod.UID &&
			text(labels, "velero.io/pvc-uid") != claim.UID {
			continue
		}
		if selected != zero || !filesystemRestoredPayload(transfer, restore, pod, claim, payload) {
			return zero
		}
		selected = benchmarkIdentity(transfer)
	}
	return selected
}

func filesystemReplayFinishedProcess(pod object, field, name, image string) bool {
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
