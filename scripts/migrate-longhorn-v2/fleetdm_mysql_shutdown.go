package main

import (
	"bytes"
	"errors"
	"strings"
	"time"
)

var errFleetDMMySQLShutdown = errors.New("the original Fleet MySQL process has no verified clean shutdown")

func proveFleetDMMySQLShutdown(pod object, original fleetDMMySQLSource, requestedAt, observedAt time.Time, logs []byte) error {
	finished, err := fleetDMMySQLExitTime(pod, original, requestedAt, observedAt)
	if err != nil || !fleetDMMySQLHasShutdownLog(logs, requestedAt, finished, observedAt) {
		return errFleetDMMySQLShutdown
	}
	return nil
}

func fleetDMMySQLExitTime(pod object, original fleetDMMySQLSource, requestedAt, observedAt time.Time) (time.Time, error) {
	if requestedAt.IsZero() || !observedAt.After(requestedAt) ||
		original.Pod.Name != fleetDMMySQLPod || original.Pod.Namespace != fleetDMNamespace ||
		!isolationUID.MatchString(original.Pod.UID) || original.Controller.Name != fleetDMMySQLController ||
		original.Controller.Namespace != fleetDMNamespace || !isolationUID.MatchString(original.Controller.UID) ||
		!postgresContainerID.MatchString(original.Container) || original.Revision == "" || original.Node == "" ||
		text(pod, "apiVersion") != "v1" || text(pod, "kind") != "Pod" || benchmarkIdentity(pod) != original.Pod ||
		!fleetDMMySQLPodOwnedBy(pod, original.Controller) || text(pod, "spec", "nodeName") != original.Node ||
		text(pod, "metadata", "labels", "controller-revision-hash") != original.Revision {
		return time.Time{}, errFleetDMMySQLShutdown
	}
	if _, err := time.Parse(time.RFC3339Nano, text(pod, "metadata", "deletionTimestamp")); err != nil {
		return time.Time{}, errFleetDMMySQLShutdown
	}
	statuses, _ := value(pod, "status", "containerStatuses").([]any)
	if len(statuses) != 1 {
		return time.Time{}, errFleetDMMySQLShutdown
	}
	status, _ := statuses[0].(object)
	restarts, known := nativeObservationUint(value(status, "restartCount"))
	if !known || restarts != original.Restarts || text(status, "name") != "mysql" ||
		text(status, "imageID") != fleetDMMySQLImage || text(status, "containerID") != original.Container {
		return time.Time{}, errFleetDMMySQLShutdown
	}
	terminated := valueObject(status, "state", "terminated")
	if text(terminated, "containerID") != original.Container || text(terminated, "startedAt") != original.StartedAt ||
		text(terminated, "reason") != "Completed" || value(terminated, "exitCode") != float64(0) {
		return time.Time{}, errFleetDMMySQLShutdown
	}
	if signal := value(terminated, "signal"); signal != nil && signal != float64(0) {
		return time.Time{}, errFleetDMMySQLShutdown
	}
	started, startErr := time.Parse(time.RFC3339Nano, original.StartedAt)
	finished, finishErr := time.Parse(time.RFC3339Nano, text(terminated, "finishedAt"))
	if startErr != nil || finishErr != nil || !started.Before(requestedAt) ||
		finished.Before(requestedAt.Truncate(time.Second)) || finished.After(observedAt) {
		return time.Time{}, errFleetDMMySQLShutdown
	}
	return finished, nil
}

func fleetDMMySQLHasShutdownLog(logs []byte, requestedAt, finished, observedAt time.Time) bool {
	// Kubernetes container state is rounded to seconds. The runtime log
	// timestamp retains finer resolution and must still belong to this stop.
	if len(logs) == 0 || len(logs) > 65536 {
		return false
	}
	for line := range bytes.SplitSeq(logs, []byte("\n")) {
		fields := strings.Fields(string(line))
		if len(fields) < 11 || fields[2] != "0" || fields[3] != "[System]" ||
			fields[4] != "[MY-010910]" || fields[5] != "[Server]" ||
			fields[7] != "Shutdown" || fields[8] != "complete" || fields[9] != "(mysqld" || fields[10] != "8.4.10)" {
			continue
		}
		emitted, runtimeErr := time.Parse(time.RFC3339Nano, fields[0])
		occurred, mysqlErr := time.Parse(time.RFC3339Nano, fields[1])
		if runtimeErr == nil && mysqlErr == nil && !emitted.Before(requestedAt) && !emitted.After(observedAt) &&
			!occurred.Before(requestedAt) && !occurred.After(finished.Add(time.Second)) {
			return true
		}
	}
	return false
}
