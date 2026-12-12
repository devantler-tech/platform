package main

import (
	"slices"
	"time"
)

const rustFSCopyExitHold = "storage.platform.devantler.tech/rustfs-copy-exit"

func rustFSOwnsOriginalPod(pod object, original rustFSSource) bool {
	return text(pod, "apiVersion") == "v1" && text(pod, "kind") == "Pod" &&
		benchmarkIdentity(pod) == original.Pod && original.Pod.Namespace == rustFSNamespace &&
		isolationUID.MatchString(original.Pod.UID) && isolationUID.MatchString(original.ReplicaSet.UID) &&
		original.ReplicaSet.Namespace == rustFSNamespace && text(pod, "spec", "nodeName") == original.Node &&
		inventoryTarget.MatchString(original.Node) && rustFSDataMount(valueObject(pod, "spec")) &&
		cnpgOperatorOwner(pod, "ReplicaSet", object{"metadata": object{"name": original.ReplicaSet.Name, "uid": original.ReplicaSet.UID}})
}

func rustFSOriginalContainer(pod object, original rustFSSource) object {
	statuses, _ := value(pod, "status", "containerStatuses").([]any)
	if len(statuses) != 1 || !postgresContainerID.MatchString(original.Container) {
		return nil
	}
	status, _ := statuses[0].(object)
	restarts, known := nativeObservationUint(value(status, "restartCount"))
	if !known || restarts != original.Restarts || text(status, "name") != rustFSWorkload ||
		!rustFSUsesPinnedImage(text(status, "imageID")) || text(status, "containerID") != original.Container {
		return nil
	}
	return status
}

func rustFSCopyHoldChanges(pod object, original rustFSSource, run, source string) ([]object, error) {
	status := rustFSOriginalContainer(pod, original)
	if !validBenchmarkOwner(run, source) || !rustFSOwnsOriginalPod(pod, original) ||
		value(pod, "metadata", "deletionTimestamp") != nil || text(pod, "status", "phase") != "Running" ||
		!conditionsTrue(valueObject(pod, "status"), "Ready") || status == nil || value(status, "ready") != true ||
		text(status, "state", "running", "startedAt") != original.StartedAt ||
		value(pod, "metadata", "annotations", rustFSCopyOwner) != nil {
		return nil, errRustFSCopy
	}
	finalizers, _ := value(pod, "metadata", "finalizers").([]any)
	if slices.Contains(finalizers, any(rustFSCopyExitHold)) {
		return nil, errRustFSCopy
	}
	return []object{
		{"op": "add", "path": "/metadata/finalizers", "value": append(slices.Clone(finalizers), rustFSCopyExitHold)},
		{"op": "add", "path": "/metadata/annotations", "value": rustFSCopyAnnotations(pod, run, source)},
	}, nil
}

func rustFSCopyExitTime(pod object, original rustFSSource, run, source string, requested, observed time.Time) (time.Time, error) {
	return rustFSOriginalExitTime(pod, original, run, source, requested, observed, true)
}

func rustFSOriginalExitTime(pod object, original rustFSSource, run, source string, requested, observed time.Time, requireClean bool) (time.Time, error) {
	finalizers, _ := value(pod, "metadata", "finalizers").([]any)
	grace, graceOK := nativeObservationUint(value(pod, "metadata", "deletionGracePeriodSeconds"))
	if !validBenchmarkOwner(run, source) || !rustFSOwnsOriginalPod(pod, original) ||
		!slices.Contains(finalizers, any(rustFSCopyExitHold)) ||
		text(pod, "metadata", "annotations", rustFSCopyOwner) != run+":"+source ||
		!graceOK || (grace != rustFSCopyShutdownGrace && grace != 0) ||
		requested.IsZero() || !observed.After(requested) {
		return time.Time{}, errRustFSCopy
	}
	deadline, deadlineErr := time.Parse(time.RFC3339Nano, text(pod, "metadata", "deletionTimestamp"))
	status := rustFSOriginalContainer(pod, original)
	terminated := valueObject(status, "state", "terminated")
	_, hasExitCode := nativeObservationUint(value(terminated, "exitCode"))
	if deadlineErr != nil || terminated == nil || text(terminated, "containerID") != original.Container ||
		text(terminated, "startedAt") != original.StartedAt || !hasExitCode {
		return time.Time{}, errRustFSCopy
	}
	started, startErr := time.Parse(time.RFC3339Nano, original.StartedAt)
	finished, finishErr := time.Parse(time.RFC3339Nano, text(terminated, "finishedAt"))
	if startErr != nil || finishErr != nil || !started.Before(requested) ||
		finished.Before(requested.Truncate(time.Second)) || finished.After(observed) {
		return time.Time{}, errRustFSCopy
	}
	// Kubernetes may reduce the grace of a terminating pod after its process exits.
	withinShutdown := finished.Before(deadline) || (grace == 0 && finished.Equal(deadline))
	if requireClean && (text(terminated, "reason") != "Completed" || value(terminated, "exitCode") != float64(0) ||
		!absentOrZero(value(terminated, "signal")) || !withinShutdown) {
		return time.Time{}, errRustFSCopy
	}
	return finished, nil
}
