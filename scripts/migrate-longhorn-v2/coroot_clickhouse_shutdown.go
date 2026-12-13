package main

import (
	"errors"
	"time"
)

var errCorootClickHouseShutdown = errors.New("the selected ClickHouse process has no verified clean shutdown")

const (
	corootClickHouseCopyFinalizer = "storage.platform.devantler.tech/clickhouse-copy"
	corootClickHouseGraceSeconds  = int64(155)
)

func corootClickHousePodMatchesMember(pod object, member corootClickHouseSource) bool {
	return member.Pod.Namespace == corootClickHouseNamespace && isolationUID.MatchString(member.Pod.UID) &&
		(member.Pod.Name == corootClickHouseController+"-0" || member.Pod.Name == corootClickHouseController+"-1") &&
		text(pod, "apiVersion") == "v1" && text(pod, "kind") == "Pod" && benchmarkIdentity(pod) == member.Pod &&
		member.Node != "" && text(pod, "spec", "nodeName") == member.Node
}

func corootClickHouseEviction(pod object, member corootClickHouseSource) (object, error) {
	process, running := corootClickHouseContainerProcess(pod)
	version := text(pod, "metadata", "resourceVersion")
	finalizers, _ := value(pod, "metadata", "finalizers").([]any)
	if !corootClickHousePodMatchesMember(pod, member) || !running || process != member.Process ||
		version == "" || text(pod, "metadata", "deletionTimestamp") != "" ||
		len(finalizers) != 1 || finalizers[0] != corootClickHouseCopyFinalizer {
		return nil, errCorootClickHouseShutdown
	}
	return corootPodEviction(member.Pod, version, corootClickHouseGraceSeconds), nil
}

func corootPodEviction(pod benchmarkResource, version string, grace int64) object {
	return object{
		"apiVersion": "policy/v1", "kind": "Eviction",
		"metadata": object{"name": pod.Name, "namespace": pod.Namespace},
		"deleteOptions": object{
			"gracePeriodSeconds": grace,
			"preconditions":      object{"uid": pod.UID, "resourceVersion": version},
		},
	}
}

// Prove termination before permitting the offline reader. Pod deletion or a
// detached CSI volume alone does not distinguish a clean stop from a forced kill.
func proveCorootClickHouseCleanShutdown(pod object, member corootClickHouseSource, requestedAt, observedAt time.Time) error {
	if !corootClickHousePodMatchesMember(pod, member) ||
		!corootContainerStoppedCleanly(pod, member.Process, corootClickHouseContainer, corootClickHouseImage, requestedAt, observedAt) {
		return errCorootClickHouseShutdown
	}
	return nil
}

func corootContainerStoppedCleanly(pod object, process corootClickHouseProcess, name, imageID string,
	requestedAt, observedAt time.Time) bool {
	if requestedAt.IsZero() || !observedAt.After(requestedAt) || !postgresContainerID.MatchString(process.Container) {
		return false
	}
	if _, err := time.Parse(time.RFC3339Nano, text(pod, "metadata", "deletionTimestamp")); err != nil {
		return false
	}
	statuses, _ := value(pod, "status", "containerStatuses").([]any)
	if len(statuses) != 1 {
		return false
	}
	status, _ := statuses[0].(object)
	restarts, known := nativeObservationUint(value(status, "restartCount"))
	if text(status, "name") != name || text(status, "imageID") != imageID ||
		text(status, "containerID") != process.Container || !known || restarts != process.Restarts {
		return false
	}
	result := valueObject(status, "state", "terminated")
	if text(result, "containerID") != process.Container ||
		text(result, "startedAt") != process.StartedAt ||
		value(result, "exitCode") != float64(0) || text(result, "reason") != "Completed" {
		return false
	}
	if signal := value(result, "signal"); signal != nil && signal != float64(0) {
		return false
	}
	started, startErr := time.Parse(time.RFC3339Nano, process.StartedAt)
	finished, finishErr := time.Parse(time.RFC3339Nano, text(result, "finishedAt"))
	return startErr == nil && finishErr == nil && started.Before(requestedAt) &&
		!finished.Before(requestedAt.Truncate(time.Second)) && !finished.After(observedAt)
}
