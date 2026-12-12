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
	return object{
		"apiVersion": "policy/v1", "kind": "Eviction",
		"metadata": object{"name": member.Pod.Name, "namespace": member.Pod.Namespace},
		"deleteOptions": object{
			"gracePeriodSeconds": corootClickHouseGraceSeconds,
			"preconditions":      object{"uid": member.Pod.UID, "resourceVersion": version},
		},
	}, nil
}

// Prove termination before permitting the offline reader. Pod deletion or a
// detached CSI volume alone does not distinguish a clean stop from a forced kill.
func proveCorootClickHouseCleanShutdown(pod object, member corootClickHouseSource, requestedAt, observedAt time.Time) error {
	if requestedAt.IsZero() || !observedAt.After(requestedAt) || !corootClickHousePodMatchesMember(pod, member) ||
		!postgresContainerID.MatchString(member.Process.Container) {
		return errCorootClickHouseShutdown
	}
	if _, err := time.Parse(time.RFC3339Nano, text(pod, "metadata", "deletionTimestamp")); err != nil {
		return errCorootClickHouseShutdown
	}
	statuses, _ := value(pod, "status", "containerStatuses").([]any)
	if len(statuses) != 1 {
		return errCorootClickHouseShutdown
	}
	status, _ := statuses[0].(object)
	restarts, known := nativeObservationUint(value(status, "restartCount"))
	if text(status, "name") != corootClickHouseContainer || text(status, "imageID") != corootClickHouseImage ||
		text(status, "containerID") != member.Process.Container || !known || restarts != member.Process.Restarts {
		return errCorootClickHouseShutdown
	}
	result := valueObject(status, "state", "terminated")
	if text(result, "containerID") != member.Process.Container ||
		text(result, "startedAt") != member.Process.StartedAt ||
		value(result, "exitCode") != float64(0) || text(result, "reason") != "Completed" {
		return errCorootClickHouseShutdown
	}
	if signal := value(result, "signal"); signal != nil && signal != float64(0) {
		return errCorootClickHouseShutdown
	}
	started, startErr := time.Parse(time.RFC3339Nano, member.Process.StartedAt)
	finished, finishErr := time.Parse(time.RFC3339Nano, text(result, "finishedAt"))
	if startErr != nil || finishErr != nil || !started.Before(requestedAt) ||
		finished.Before(requestedAt.Truncate(time.Second)) || finished.After(observedAt) {
		return errCorootClickHouseShutdown
	}
	return nil
}
