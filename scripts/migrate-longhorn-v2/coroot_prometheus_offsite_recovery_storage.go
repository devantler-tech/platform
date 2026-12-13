package main

import (
	"context"
	"errors"
	"reflect"
	"time"
)

func (j corootPrometheusReplayJournalState) readCorootPrometheusReplayRetirement(
	ctx context.Context, c client, assets filesystemReplayManifests,
) (corootPrometheusReplayRetirement, error) {
	var zero corootPrometheusReplayRetirement
	pod, err := j.readCorootPrometheusRecoveryPod(ctx, c)
	if err != nil {
		return zero, err
	}
	claimID := j.Attempt.asset("claim")
	claim, err := c.get(ctx, "persistentvolumeclaim", text(assets.claim, "metadata", "namespace"), corootPrometheusReplayClaim, true)
	if err != nil {
		return zero, err
	}
	retirement := corootPrometheusReplayRetirement{Pod: benchmarkIdentity(pod)}
	if claim == nil || text(claim, "status", "phase") == "Pending" {
		if !prometheusUnprovisionedReplayScratch(claim, assets.claim, claimID, pod) {
			return zero, errCorootPrometheusOffsiteArchive
		}
		if err := j.verifyCorootPrometheusReplayBackendAbsent(ctx, c); err != nil {
			return zero, err
		}
		return retirement, nil
	}
	if !prometheusBoundScratch(claim, assets.claim, claimID, "pvc-"+claimID.UID) {
		return zero, errCorootPrometheusOffsiteArchive
	}
	pvName := text(claim, "spec", "volumeName")
	pv, err := c.get(ctx, "persistentvolume", "", pvName, false)
	if err != nil || !recoveredNativeObject(pv, "v1", "PersistentVolume", "") ||
		text(pv, "spec", "csi", "driver") != "driver.longhorn.io" || text(pv, "spec", "csi", "volumeHandle") != pvName ||
		text(pv, "spec", "claimRef", "uid") != claimID.UID || text(pv, "spec", "claimRef", "name") != claimID.Name ||
		text(pv, "spec", "claimRef", "namespace") != claimID.Namespace || text(pv, "spec", "storageClassName") != "longhorn-v2" ||
		text(pv, "status", "phase") != "Bound" || !providerRWOFilesystem(pv) {
		return zero, errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	volume, err := c.get(ctx, "volumes.longhorn.io", "longhorn-system", pvName, false)
	if err != nil || !recoveredNativeObject(volume, "longhorn.io/v1beta2", "Volume", "longhorn-system") ||
		text(volume, "spec", "dataEngine") != "v2" || text(volume, "status", "kubernetesStatus", "pvName") != pvName ||
		text(volume, "status", "kubernetesStatus", "pvcName") != claimID.Name ||
		text(volume, "status", "kubernetesStatus", "namespace") != claimID.Namespace {
		return zero, errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	retirement.PV, retirement.Volume = benchmarkIdentity(pv), benchmarkIdentity(volume)
	if !retirement.valid(j.Attempt) {
		return zero, errCorootPrometheusOffsiteArchive
	}
	return retirement, nil
}

func (j corootPrometheusReplayJournalState) readCorootPrometheusRecoveryPod(ctx context.Context, c client) (object, error) {
	a := j.Attempt
	namespace := corootPrometheusReplayPrefix + a.Run
	pods, err := c.list(ctx, "pods", namespace)
	if err != nil || !recoveredStorageInventory(pods, "v1", "Pod", namespace) || len(pods) > 1 {
		return nil, errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	if len(pods) == 0 {
		return nil, nil
	}
	pod, restore := pods[0], a.asset("restore")
	helper := "docker.io/velero/velero@sha256:" + a.HelperDigest
	node := text(pod, "spec", "nodeName")
	desired := corootPrometheusOffsitePod(a.Run, helper, a.Observation.Archive, restore)
	expected, err := c.expectedCopyPodTopology(ctx, pod, desired, node)
	if err != nil || !stageResourceMatches(restore, namespace, "velero") ||
		!reflect.DeepEqual(value(pod, "spec", "nodeSelector"), value(desired, "spec", "nodeSelector")) ||
		!matchStorageCopyVolumePodShape(pod, expected, namespace, corootPrometheusReplayOwner) {
		return nil, errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	return pod, nil
}

func prometheusUnprovisionedReplayScratch(claim, desired object, id benchmarkResource, reader object) bool {
	if claim == nil {
		return reader == nil
	}
	// The caller has already checked the exact replay Pod shape and a terminal
	// Velero restore. An unscheduled reader can be retired before its pending
	// claim, as long as no provisioner has selected a node for the claim.
	return prometheusPendingScratch(claim, desired, id) &&
		(reader == nil || text(reader, "status", "phase") == "Pending" && text(reader, "spec", "nodeName") == "")
}

func prometheusPendingScratch(claim, desired object, id benchmarkResource) bool {
	return openBaoAuditReplayAssetMatches(claim, desired, id) && text(claim, "status", "phase") == "Pending" &&
		text(claim, "spec", "volumeName") == "" && text(claim, "metadata", "annotations", "volume.kubernetes.io/selected-node") == ""
}

func prometheusBoundScratch(claim, desired object, id benchmarkResource, pvName string) bool {
	return filesystemReplayBoundScratch(claim, desired, id, pvName, corootPrometheusReplayClaim, corootPrometheusReplayOwner)
}

func filesystemReplayBoundScratch(claim, desired object, id benchmarkResource, pvName, claimName, owner string) bool {
	size := text(desired, "spec", "resources", "requests", "storage")
	run := text(desired, "metadata", "labels", owner)
	return stageResourceMatches(id, claimName, text(desired, "metadata", "namespace")) &&
		recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", id.Namespace) && benchmarkIdentity(claim) == id &&
		value(claim, "metadata", "ownerReferences") == nil && value(claim, "spec", "dataSource") == nil &&
		value(claim, "spec", "dataSourceRef") == nil && providerRWOFilesystem(claim) &&
		text(claim, "metadata", "labels", owner) == run && validCanonicalRunID(run) &&
		text(claim, "metadata", "labels", "velero.io/exclude-from-backup") == "true" &&
		text(claim, "spec", "storageClassName") == "longhorn-v2" && text(claim, "spec", "volumeName") == pvName &&
		size != "" && text(claim, "spec", "resources", "requests", "storage") == size &&
		text(claim, "status", "phase") == "Bound" && text(claim, "status", "capacity", "storage") == size
}

func (j corootPrometheusReplayJournalState) verifyCorootPrometheusReplayBackendAbsent(ctx context.Context, c client) error {
	return verifyFilesystemReplayBackendAbsent(ctx, c, corootPrometheusReplayPrefix+j.Attempt.Run,
		j.Attempt.asset("claim"), errCorootPrometheusOffsiteArchive)
}

func verifyFilesystemReplayBackendAbsent(ctx context.Context, c client, namespace string, claim benchmarkResource, refused error) error {
	graph, err := readNativeRestoreStorageGraph(ctx, c)
	if err != nil {
		return err
	}
	name := ""
	if claim.UID != "" {
		name = "pvc-" + claim.UID
	}
	for _, query := range nativeRestoreSourceQueries {
		items, ok := graph[query.resource]
		if !ok || items == nil {
			return refused
		}
		for _, item := range items {
			id := benchmarkIdentity(item)
			if !isolationUID.MatchString(id.UID) || id.Namespace != query.namespace || id.Name == "" ||
				text(item, "metadata", "resourceVersion") == "" {
				return refused
			}
			association := text(item, "spec", query.association)
			if query.resource == "volumeattachments.storage.k8s.io" {
				association = text(item, "spec", "source", query.association)
			}
			if text(item, "spec", "claimRef", "namespace") == namespace ||
				text(item, "status", "kubernetesStatus", "namespace") == namespace ||
				name != "" && (text(item, "metadata", "name") == name || association == name ||
					text(item, "spec", "csi", "volumeHandle") == name || text(item, "metadata", "labels", "longhornvolume") == name ||
					text(item, "spec", "claimRef", "uid") == claim.UID) {
				return refused
			}
		}
	}
	return nil
}

func (j corootPrometheusReplayJournalState) retireCorootPrometheusRecoveryStorage(
	ctx context.Context, c client, source string, assets filesystemReplayManifests,
) error {
	a := j.Attempt
	retirement := *a.Retirement
	pod, err := j.readCorootPrometheusRecoveryPod(ctx, c)
	if err != nil || pod != nil && benchmarkIdentity(pod) != retirement.Pod {
		return errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	if pod != nil {
		if err := c.deleteObserved(ctx, source, "/api/v1/namespaces/"+retirement.Pod.Namespace+"/pods/"+retirement.Pod.Name, pod); err != nil {
			return err
		}
	}
	if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		current, err := j.readCorootPrometheusRecoveryPod(ctx, c)
		if err != nil || current != nil {
			return errors.Join(err, errCorootPrometheusOffsiteArchive)
		}
		return nil
	}); err != nil {
		return err
	}
	claimID := a.asset("claim")
	ns := corootPrometheusReplayPrefix + a.Run
	claim, err := c.get(ctx, "persistentvolumeclaim", ns, corootPrometheusReplayClaim, true)
	if err != nil || claim != nil && benchmarkIdentity(claim) != claimID {
		return errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	if claim != nil && value(claim, "metadata", "deletionTimestamp") == nil {
		if retirement.PV == (benchmarkResource{}) {
			if !prometheusPendingScratch(claim, assets.claim, claimID) || j.verifyCorootPrometheusReplayBackendAbsent(ctx, c) != nil {
				return errCorootPrometheusOffsiteArchive
			}
			if err := c.deleteObserved(ctx, source, "/api/v1/namespaces/"+ns+"/persistentvolumeclaims/"+claimID.Name, claim); err != nil {
				return err
			}
		} else if err := j.reclaimCorootPrometheusRecoveryBackend(ctx, c, source, assets.claim); err != nil {
			return err
		}
	}
	return waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		claim, err := c.get(ctx, "persistentvolumeclaim", ns, corootPrometheusReplayClaim, true)
		if err != nil || claim != nil {
			return errors.Join(err, errCorootPrometheusOffsiteArchive)
		}
		return j.verifyCorootPrometheusReplayBackendAbsent(ctx, c)
	})
}

func (j corootPrometheusReplayJournalState) reclaimCorootPrometheusRecoveryBackend(
	ctx context.Context, c client, source string, desiredClaim object,
) error {
	a := j.Attempt
	r := a.Retirement
	// The detached reader addresses the exact Pod name even if Velero never started it.
	pod := benchmarkResource{Name: a.Observation.Archive.Pod.Name, Namespace: corootPrometheusReplayPrefix + a.Run}
	storage := filesystemReplayStorage{Restore: a.asset("restore"), Pod: pod, Claim: a.asset("claim"), PV: r.PV, Volume: r.Volume}
	read := func(ctx context.Context, policy string) (object, object, error) {
		match := func(o object) bool { return prometheusBoundScratch(o, desiredClaim, storage.Claim, storage.PV.Name) }
		return readFilesystemReplayDetachedScratch(ctx, c, storage, storage.Claim.Name, storage.Claim.Namespace,
			policy, match, errCorootPrometheusOffsiteArchive)
	}
	pv, err := c.get(ctx, "persistentvolume", "", r.PV.Name, false)
	if err != nil || benchmarkIdentity(pv) != r.PV {
		return errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	reclaim := text(pv, "spec", "persistentVolumeReclaimPolicy")
	if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		_, _, err := read(ctx, reclaim)
		return err
	}); err != nil {
		return err
	}
	return reclaimFilesystemReplayScratch(ctx, c, source, reclaim, storage, read, errCorootPrometheusOffsiteArchive)
}
