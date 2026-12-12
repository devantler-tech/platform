package main

import (
	"errors"
	"time"
)

const (
	corootApplicationImageID           = "ghcr.io/devantler-tech/platform-coroot@sha256:349e38658eda82fb8d4e605d649bd4777f6c664ed1791920500254feed00786d"
	corootApplicationShutdownFinalizer = "storage.platform.devantler.tech/coroot-application-copy"
	corootApplicationShutdownGrace     = int64(30)
)

var errCorootApplicationShutdown = errors.New("the selected Coroot application process has no verified clean shutdown")

func corootApplicationShutdownPod(pod object, member corootApplicationMember) bool {
	return (member.Pod.Name == corootApplication+"-0" || member.Pod.Name == corootApplication+"-1") &&
		stageResourceMatches(member.Pod, member.Pod.Name, corootApplicationNamespace) &&
		providerStatsWorker.MatchString(member.Node.Name) && isolationUID.MatchString(member.Node.UID) &&
		text(pod, "apiVersion") == "v1" && text(pod, "kind") == "Pod" && benchmarkIdentity(pod) == member.Pod &&
		text(pod, "spec", "nodeName") == member.Node.Name &&
		value(pod, "spec", "terminationGracePeriodSeconds") == float64(corootApplicationShutdownGrace)
}

func corootApplicationProcess(pod object, member corootApplicationMember) (corootClickHouseProcess, bool) {
	if !corootApplicationShutdownPod(pod, member) {
		return corootClickHouseProcess{}, false
	}
	return readCorootContainerProcess(pod, "coroot", corootApplicationImageID)
}

func corootApplicationShutdownProtected(pod object) bool {
	finalizers, _ := value(pod, "metadata", "finalizers").([]any)
	return len(finalizers) == 1 && finalizers[0] == corootApplicationShutdownFinalizer
}

func corootApplicationEviction(pod object, member corootApplicationMember, previous corootClickHouseProcess) (object, error) {
	current, ok := corootApplicationProcess(pod, member)
	version := text(pod, "metadata", "resourceVersion")
	if !ok || current != previous || version == "" || value(pod, "metadata", "deletionTimestamp") != nil ||
		!corootApplicationShutdownProtected(pod) {
		return nil, errCorootApplicationShutdown
	}
	return corootPodEviction(member.Pod, version, corootApplicationShutdownGrace), nil
}

func proveCorootApplicationShutdown(pod object, member corootApplicationMember, process corootClickHouseProcess,
	requestedAt, observedAt time.Time) error {
	if !corootApplicationShutdownPod(pod, member) || !corootApplicationShutdownProtected(pod) ||
		!corootContainerStoppedCleanly(pod, process, "coroot", corootApplicationImageID, requestedAt, observedAt) {
		return errCorootApplicationShutdown
	}
	return nil
}
