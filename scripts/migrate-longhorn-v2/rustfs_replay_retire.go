package main

import (
	"context"
	"errors"
	"time"

	"github.com/devantler-tech/platform/internal/namespaceinventory"
)

func (j *rustFSReplayJournal) retire(ctx context.Context, c client, currentSource, earlierRun string, plan rustFSReplayPlan) error {
	record := j.record
	if !record.Compared || record.Retired || plan.Source != record.Observation ||
		(earlierRun != "" && earlierRun != record.Run) ||
		sourceCurrent(ctx, c.run, currentSource) != nil {
		return errRustFSReplayScope
	}
	if err := j.verifyCompletedRestore(ctx, c, plan); err != nil {
		return err
	}
	if !record.Retiring {
		// A recovery invocation has already rebound the terminal owner's
		// comparison. Its deadline-bound reader may have stopped since then.
		if earlierRun == "" {
			if err := j.verifyReader(ctx, c, plan); err != nil {
				return err
			}
		}
		next := j.record
		next.Retiring = true
		if err := j.saveFrom(ctx, c, currentSource, next); err != nil {
			return err
		}
	}
	helper := "docker.io/velero/velero@sha256:" + record.HelperDigest
	for _, pod := range []struct {
		role    string
		desired object
	}{
		{"reader", rustFSReplayApplication(record.Run)},
		{"transfer-pod", rustFSReplayTransferPod(record.Run, helper, record.Observation.Archive, record.resource("restore"))},
	} {
		id := record.resource(pod.role)
		before, err := c.get(ctx, "pod", id.Namespace, id.Name, true)
		if err != nil || before != nil && !c.matchesRustFSReplayAsset(ctx, before, pod.desired, id, record.Run) {
			return errRustFSReplayScope
		}
		if before != nil && removeScratch(ctx, c, currentSource, "pod", id.Namespace,
			"/api/v1/namespaces/"+id.Namespace+"/pods/"+id.Name, before) != nil {
			return errRustFSReplayScope
		}
	}
	if err := j.retireStorage(ctx, c, currentSource, plan); err != nil {
		return err
	}
	credential := record.resource("credential")
	secret, err := c.get(ctx, "secret", credential.Namespace, credential.Name, true)
	if err != nil {
		return err
	}
	if secret != nil {
		if _, err := rustFSReplayCredentials(secret, record.Run, credential); err != nil {
			return err
		}
		if err := c.deleteObserved(ctx, currentSource, "/api/v1/namespaces/"+credential.Namespace+"/secrets/"+credential.Name, secret); err != nil {
			return err
		}
	}
	return j.finalize(ctx, c, currentSource, earlierRun, plan)
}

func (j rustFSReplayJournal) retireStorage(ctx context.Context, c client, currentSource string, plan rustFSReplayPlan) error {
	record := j.record
	claimID, pvID, volumeID := record.resource("claim"), record.resource("pv"), record.resource("volume")
	storage := map[string]benchmarkResource{
		"PersistentVolumeClaim": claimID, "PersistentVolume": pvID, "LonghornVolume": volumeID,
	}
	present, err := c.get(ctx, "persistentvolumeclaim", claimID.Namespace, claimID.Name, true)
	if err != nil || present != nil && benchmarkIdentity(present) != claimID {
		return errRustFSReplayScope
	}
	if present != nil {
		if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
			return verifyReplayVolumeDetached(ctx, c, pvID, volumeID, errRustFSReplayScope)
		}); err != nil {
			return err
		}
		pv, _, err := j.readRetiringStorage(ctx, c, plan)
		if err != nil || sourceCurrent(ctx, c.run, currentSource) != nil {
			return errRustFSReplayScope
		}
		if text(pv, "spec", "persistentVolumeReclaimPolicy") == "Retain" {
			if err := c.patch(ctx, "persistentvolume", "", pv,
				object{"op": "test", "path": "/spec/claimRef", "value": valueObject(pv, "spec", "claimRef")},
				object{"op": "test", "path": "/spec/persistentVolumeReclaimPolicy", "value": "Retain"},
				object{"op": "replace", "path": "/spec/persistentVolumeReclaimPolicy", "value": "Delete"}); err != nil {
				return err
			}
		}
		var claim object
		if err := waitReadyWithin(ctx, time.Minute, func(ctx context.Context) error {
			pv, current, err := j.readRetiringStorage(ctx, c, plan)
			if err != nil || !openBaoStagingCSIReady(pv) {
				return errRustFSReplayScope
			}
			claim = current
			return nil
		}); err != nil {
			return err
		}
		if err := c.deleteObserved(ctx, currentSource,
			"/api/v1/namespaces/"+claimID.Namespace+"/persistentvolumeclaims/"+claimID.Name, claim); err != nil {
			return err
		}
	}
	return waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		current, err := c.get(ctx, "persistentvolumeclaim", claimID.Namespace, claimID.Name, true)
		if err != nil || current != nil {
			return errRustFSReplayScope
		}
		graph, err := readNativeRestoreStorageGraph(ctx, c)
		if err != nil {
			return errors.Join(errReadinessTerminal, err)
		}
		return verifyNativeRestoreStorageAbsent(storage, graph)
	})
}

func (j rustFSReplayJournal) readRetiringStorage(ctx context.Context, c client, plan rustFSReplayPlan) (object, object, error) {
	record := j.record
	claimID, pvID, volumeID := record.resource("claim"), record.resource("pv"), record.resource("volume")
	if !record.Retiring || verifyReplayVolumeDetached(ctx, c, pvID, volumeID, errRustFSReplayScope) != nil {
		return nil, nil, errRustFSReplayScope
	}
	pods, err := c.list(ctx, "pods", claimID.Namespace)
	if err != nil || pods == nil || !recoveredStorageInventory(pods, "v1", "Pod", claimID.Namespace) {
		return nil, nil, errRustFSReplayScope
	}
	for _, pod := range pods {
		if podReferencesClaim(pod, claimID.Name) {
			return nil, nil, errRustFSReplayScope
		}
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", claimID.Namespace, claimID.Name, false)
	if err != nil || benchmarkIdentity(claim) != claimID {
		return nil, nil, errRustFSReplayScope
	}
	claims, err := c.list(ctx, "persistentvolumeclaims", "*")
	if err != nil || claims == nil {
		return nil, nil, errRustFSReplayScope
	}
	references := 0
	for _, candidate := range claims {
		if text(candidate, "spec", "volumeName") == pvID.Name {
			if benchmarkIdentity(candidate) != claimID || text(candidate, "metadata", "resourceVersion") != text(claim, "metadata", "resourceVersion") {
				return nil, nil, errRustFSReplayScope
			}
			references++
		}
	}
	if references != 1 {
		return nil, nil, errRustFSReplayScope
	}
	pvs, err := c.list(ctx, "persistentvolumes", "")
	if err != nil || !recoveredStorageInventory(pvs, "v1", "PersistentVolume", "") {
		return nil, nil, errRustFSReplayScope
	}
	var pv object
	for _, candidate := range pvs {
		if text(candidate, "metadata", "name") != pvID.Name && text(candidate, "spec", "csi", "volumeHandle") != volumeID.Name {
			continue
		}
		if pv != nil || benchmarkIdentity(candidate) != pvID {
			return nil, nil, errRustFSReplayScope
		}
		pv = candidate
	}
	volume, err := c.get(ctx, "volumes.longhorn.io", rustFSReplayJournalNamespace, volumeID.Name, false)
	reclaim := text(pv, "spec", "persistentVolumeReclaimPolicy")
	if err != nil || benchmarkIdentity(volume) != volumeID || !rustFSReplayAllocationMatches(record.Run, claim, pv, volume, plan.Assets.claim, reclaim) {
		return nil, nil, errRustFSReplayScope
	}
	return pv, claim, nil
}

func (j rustFSReplayJournal) verifyCompletedRestore(ctx context.Context, c client, plan rustFSReplayPlan) error {
	restoreID := j.record.resource("restore")
	restore, err := c.get(ctx, "restores.velero.io", restoreID.Namespace, restoreID.Name, false)
	if err != nil || !rustFSReplayRestoreMatches(restore, plan.Assets.restore, j.record.Run, restoreID) || cleanVeleroResult(restore) != nil {
		return errRustFSReplayScope
	}
	return nil
}

func (j *rustFSReplayJournal) finalize(ctx context.Context, c client, currentSource, earlierRun string, plan rustFSReplayPlan) error {
	record := j.record
	if err := j.verifyCompletedRestore(ctx, c, plan); err != nil {
		return err
	}
	id := record.resource("modifiers")
	modifier, err := c.get(ctx, "configmap", id.Namespace, id.Name, true)
	if err != nil || modifier != nil && !c.matchesRustFSReplayAsset(ctx, modifier, plan.Assets.modifiers, id, record.Run) {
		return errRustFSReplayScope
	}
	if modifier != nil {
		if err := c.deleteObserved(ctx, currentSource, "/api/v1/namespaces/"+id.Namespace+"/configmaps/"+id.Name, modifier); err != nil {
			return err
		}
	}
	namespace := record.resource("namespace")
	current, err := c.get(ctx, "namespace", "", namespace.Name, true)
	if err != nil || current != nil && benchmarkIdentity(current) != namespace {
		return errRustFSReplayScope
	}
	if current != nil {
		empty, err := readEmptyFilesystemReplayNamespace(ctx, c, record.Run, earlierRun, namespace, record.resource("network"), plan.Assets.namespace,
			namespaceinventory.ObserveRustFSReplay, errRustFSReplayScope)
		if err != nil {
			return err
		}
		if err := c.deleteObserved(ctx, currentSource, "/api/v1/namespaces/"+namespace.Name, empty); err != nil {
			return err
		}
	}
	if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		observed, err := c.get(ctx, "namespace", "", namespace.Name, true)
		if err != nil || observed != nil {
			return errRustFSReplayScope
		}
		return nil
	}); err != nil {
		return err
	}
	if err := removeReplayAdmission(ctx, c, plan.Policy, currentSource, record.resource("policy"), record.resource("binding"), true); err != nil {
		return err
	}
	observation, err := c.readRustFSV2Replay(ctx, record.CutoverRun, record.Observation.Archive.Backup, plan.Storage.Disks)
	if err != nil || observation.Claim != record.Observation.Claim || observation.CopyJournal != record.Observation.CopyJournal ||
		observation.Archive != record.Observation.Archive {
		return errRustFSReplayScope
	}
	next := j.record
	next.Retired = true
	return j.saveFrom(ctx, c, currentSource, next)
}
