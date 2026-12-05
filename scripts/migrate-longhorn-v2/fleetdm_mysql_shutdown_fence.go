package main

import (
	"errors"
	"slices"
	"time"
)

const fleetDMShutdownFinalizer = "storage.platform.devantler.tech/fleetdm-mysql-shutdown"

type fleetDMShutdownReadback struct {
	requested, observed time.Time
	log                 []byte
}

func fleetDMShutdownFinalizerChanges(pod object, original fleetDMMySQLSource, owner, source string, release *fleetDMShutdownReadback) ([]object, error) {
	if !validBenchmarkOwner(owner, source) || text(pod, "apiVersion") != "v1" || text(pod, "kind") != "Pod" ||
		benchmarkIdentity(pod) != original.Pod || original.Pod.Name != fleetDMMySQLPod || original.Pod.Namespace != fleetDMNamespace ||
		!isolationUID.MatchString(original.Pod.UID) || text(pod, "metadata", "resourceVersion") == "" ||
		!fleetDMMySQLPodOwnedBy(pod, original.Controller) || text(pod, "spec", "nodeName") != original.Node ||
		original.Revision == "" || text(pod, "metadata", "labels", "controller-revision-hash") != original.Revision {
		return nil, errFleetDMMySQLShutdown
	}
	now := value(pod, "metadata", "finalizers")
	raw, known := now.([]any)
	if !known && now != nil {
		return nil, errFleetDMMySQLShutdown
	}
	currentOwner := value(pod, "metadata", "annotations", fleetDMPauseOwner)
	bound, err := fleetDMOwnedFinalizer(raw)
	if err != nil {
		return nil, err
	}
	if release != nil {
		if bound < 0 || currentOwner != owner+":"+source ||
			proveFleetDMMySQLShutdown(pod, original, release.requested, release.observed, release.log) != nil {
			return nil, errFleetDMMySQLShutdown
		}
		return fleetDMShutdownReleaseEdits(raw, bound, owner+":"+source), nil
	}
	if value(pod, "metadata", "deletionTimestamp") != nil || bound >= 0 || currentOwner != nil ||
		text(pod, "status", "phase") != "Running" || !ready(valueObject(pod, "status")) || !fleetDMOriginalRunningEpoch(pod, original) {
		return nil, errFleetDMMySQLShutdown
	}
	annotations := object{}
	for name, value := range valueObject(pod, "metadata", "annotations") {
		annotations[name] = value
	}
	annotations[fleetDMPauseOwner] = owner + ":" + source
	return []object{
		{"op": "add", "path": "/metadata/finalizers", "value": append(slices.Clone(raw), fleetDMShutdownFinalizer)},
		{"op": "add", "path": "/metadata/annotations", "value": annotations},
	}, nil
}

// Recovery restarts the same retained writer. The copy path still requires
// the original MySQL shutdown log before releasing the held Pod.
func fleetDMExitedOriginalHoldChanges(pod object, original fleetDMMySQLSource, run, source string, requested, observed time.Time) ([]object, error) {
	raw, _ := value(pod, "metadata", "finalizers").([]any)
	index, err := fleetDMOwnedFinalizer(raw)
	owner := run + ":" + source
	if err != nil || index < 0 || !validBenchmarkOwner(run, source) ||
		text(pod, "metadata", "resourceVersion") == "" || text(pod, "metadata", "annotations", fleetDMPauseOwner) != owner {
		return nil, errFleetDMMySQLShutdown
	}
	if _, err := fleetDMMySQLExitTime(pod, original, requested, observed); err != nil {
		return nil, err
	}
	return fleetDMShutdownReleaseEdits(raw, index, owner), nil
}

func fleetDMShutdownReleaseEdits(raw []any, index int, owner string) []object {
	return []object{
		{"op": "test", "path": "/metadata/annotations/storage.platform.devantler.tech~1fleetdm-cutover-owner", "value": owner},
		{"op": "test", "path": "/metadata/finalizers", "value": raw},
		{"op": "replace", "path": "/metadata/finalizers", "value": slices.Delete(slices.Clone(raw), index, index+1)},
		{"op": "remove", "path": "/metadata/annotations/storage.platform.devantler.tech~1fleetdm-cutover-owner"},
	}
}

func fleetDMOriginalRunningEpoch(pod object, original fleetDMMySQLSource) bool {
	statuses, _ := value(pod, "status", "containerStatuses").([]any)
	if len(statuses) != 1 || !postgresContainerID.MatchString(original.Container) || original.StartedAt == "" {
		return false
	}
	status, _ := statuses[0].(object)
	restarts, known := nativeObservationUint(value(status, "restartCount"))
	return known && restarts == original.Restarts && text(status, "name") == "mysql" &&
		text(status, "imageID") == fleetDMMySQLImage && text(status, "containerID") == original.Container &&
		value(status, "ready") == true && text(status, "state", "running", "startedAt") == original.StartedAt
}

func fleetDMOwnedFinalizer(raw []any) (int, error) {
	index := -1
	seen := map[string]bool{}
	for i, entry := range raw {
		value, ok := entry.(string)
		if !ok || value == "" || seen[value] {
			return -1, errors.New("the FleetDM Pod finalizer list is invalid")
		}
		seen[value] = true
		if value == fleetDMShutdownFinalizer {
			index = i
		}
	}
	return index, nil
}
