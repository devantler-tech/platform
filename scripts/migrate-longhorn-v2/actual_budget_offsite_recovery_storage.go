package main

import (
	"context"
	"errors"
	"reflect"
	"time"
)

type actualBudgetOffsiteRetirement struct {
	Pod, PV, Volume benchmarkResource
	Complete        bool
}

func (r actualBudgetOffsiteRetirement) valid(a actualBudgetOffsiteAttempt) bool {
	if a.Pending != "" || a.Retired || a.asset("claim").UID != "" && a.asset("claim").UID == a.Observation.Claim.UID {
		return false
	}
	empty := benchmarkResource{}
	claim, restore := a.asset("claim"), a.asset("restore")
	if r.Pod != empty && (restore == empty || claim == empty ||
		!stageResourceMatches(r.Pod, a.Observation.Archived.Pod.Name, actualBudgetReplayNamespacePrefix+a.Run) ||
		r.Pod.UID == a.Observation.Archived.Pod.UID) {
		return false
	}
	if a.Proof != nil && (r.Pod != empty && r.Pod != a.Proof.Target.Pod ||
		r.PV != empty && (r.PV != a.Proof.PV || r.Volume != a.Proof.Volume)) {
		return false
	}
	if r.PV == empty && r.Volume == empty {
		return true
	}
	return claim != empty && stageResourceMatches(r.PV, "pvc-"+claim.UID, "") &&
		stageResourceMatches(r.Volume, r.PV.Name, "longhorn-system") &&
		r.PV.UID != a.Observation.PV.UID && r.Volume.UID != a.Observation.Volume.UID &&
		r.PV.UID != r.Volume.UID && r.PV.UID != claim.UID && r.Volume.UID != claim.UID
}

func (r *actualBudgetOffsiteRetirement) completes(prior actualBudgetOffsiteRetirement) bool {
	prior.Complete = true
	return r != nil && *r == prior
}

func (r *actualBudgetOffsiteRetirement) advances(prior actualBudgetOffsiteRetirement) bool {
	empty := benchmarkResource{}
	return !prior.Complete && (r.completes(prior) ||
		r != nil && !r.Complete && r.Pod == prior.Pod && prior.PV == empty && prior.Volume == empty &&
			r.PV != empty && r.Volume != empty)
}

func (j actualBudgetOffsiteJournal) verifyActualBudgetOffsiteBackendAbsent(ctx context.Context, c client) error {
	return verifyFilesystemReplayBackendAbsent(ctx, c, actualBudgetReplayNamespacePrefix+j.Attempt.Run,
		j.Attempt.asset("claim"), errActualBudgetOffsiteSource)
}

func (j actualBudgetOffsiteJournal) readActualBudgetOffsiteRecoveryPod(ctx context.Context, c client, helper string) (object, error) {
	a := j.Attempt
	ns := actualBudgetReplayNamespacePrefix + a.Run
	pods, err := c.list(ctx, "pods", ns)
	if err != nil || !recoveredStorageInventory(pods, "v1", "Pod", ns) || len(pods) > 1 {
		return nil, errors.Join(err, errActualBudgetOffsiteSource)
	}
	if len(pods) == 0 {
		return nil, nil
	}
	pod, restore := pods[0], a.asset("restore")
	if !stageResourceMatches(restore, ns, "velero") || text(pod, "metadata", "name") != a.Observation.Archived.Pod.Name {
		return nil, errActualBudgetOffsiteSource
	}
	desired := actualBudgetOffsiteReplayPod(a.Run, helper, a.Observation, restore)
	expected, err := c.expectedCopyPodTopology(ctx, pod, desired, text(pod, "spec", "nodeName"))
	if err != nil || !reflect.DeepEqual(value(pod, "spec", "nodeSelector"), value(desired, "spec", "nodeSelector")) ||
		!matchStorageCopyVolumePodShape(pod, expected, ns, actualBudgetReplayOwner) {
		return nil, errors.Join(err, errActualBudgetOffsiteSource)
	}
	return pod, nil
}

func (j actualBudgetOffsiteJournal) readActualBudgetOffsiteRetirement(ctx context.Context, c client, helper string,
	assets filesystemReplayManifests,
) (actualBudgetOffsiteRetirement, error) {
	var zero actualBudgetOffsiteRetirement
	a := j.Attempt
	ns := actualBudgetReplayNamespacePrefix + a.Run
	pod, err := j.readActualBudgetOffsiteRecoveryPod(ctx, c, helper)
	if err != nil {
		return zero, err
	}
	claimID := a.asset("claim")
	claim, err := c.get(ctx, "persistentvolumeclaim", ns, actualBudgetReplayClaim, true)
	if err != nil {
		return zero, err
	}
	r := actualBudgetOffsiteRetirement{Pod: benchmarkIdentity(pod)}
	if claim == nil || text(claim, "status", "phase") == "Pending" {
		if !prometheusUnprovisionedReplayScratch(claim, assets.claim, claimID, pod) ||
			j.verifyActualBudgetOffsiteBackendAbsent(ctx, c) != nil || !r.valid(a) {
			return zero, errActualBudgetOffsiteSource
		}
		return r, nil
	}
	pvName := "pvc-" + claimID.UID
	if !filesystemReplayBoundScratch(claim, assets.claim, claimID, pvName, actualBudgetReplayClaim, actualBudgetReplayOwner) {
		return zero, errActualBudgetOffsiteSource
	}
	pv, err := c.get(ctx, "persistentvolume", "", pvName, false)
	if err != nil || !recoveredNativeObject(pv, "v1", "PersistentVolume", "") ||
		text(pv, "spec", "csi", "driver") != "driver.longhorn.io" || text(pv, "spec", "csi", "volumeHandle") != pvName ||
		text(pv, "spec", "claimRef", "uid") != claimID.UID || text(pv, "spec", "claimRef", "name") != claimID.Name ||
		text(pv, "spec", "claimRef", "namespace") != claimID.Namespace || text(pv, "spec", "storageClassName") != "longhorn-v2" ||
		text(pv, "status", "phase") != "Bound" || !providerRWOFilesystem(pv) {
		return zero, errors.Join(err, errActualBudgetOffsiteSource)
	}
	volume, err := c.get(ctx, "volumes.longhorn.io", "longhorn-system", pvName, false)
	if err != nil || !recoveredNativeObject(volume, "longhorn.io/v1beta2", "Volume", "longhorn-system") ||
		text(volume, "spec", "dataEngine") != "v2" || text(volume, "status", "kubernetesStatus", "pvName") != pvName ||
		text(volume, "status", "kubernetesStatus", "pvcName") != claimID.Name ||
		text(volume, "status", "kubernetesStatus", "namespace") != claimID.Namespace {
		return zero, errors.Join(err, errActualBudgetOffsiteSource)
	}
	r.PV, r.Volume = benchmarkIdentity(pv), benchmarkIdentity(volume)
	if !r.valid(a) {
		return zero, errActualBudgetOffsiteSource
	}
	return r, nil
}

func (j *actualBudgetOffsiteJournal) retireInterruptedActualBudgetStorage(ctx context.Context, c client, source, helper string,
	assets filesystemReplayManifests,
) error {
	if _, err := j.readStoppedActualBudgetOffsiteRestore(ctx, c, assets.restore); err != nil {
		return err
	}
	a, r := j.Attempt, *j.Attempt.Recovery
	ns := actualBudgetReplayNamespacePrefix + a.Run
	pod, err := j.readActualBudgetOffsiteRecoveryPod(ctx, c, helper)
	if err != nil || pod != nil && benchmarkIdentity(pod) != r.Pod {
		return errors.Join(err, errActualBudgetOffsiteSource)
	}
	if pod != nil {
		if err := c.deleteObserved(ctx, source, "/api/v1/namespaces/"+ns+"/pods/"+r.Pod.Name, pod); err != nil {
			return err
		}
	}
	if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		pods, err := c.list(ctx, "pods", ns)
		if err != nil || pods == nil || len(pods) != 0 {
			return errors.Join(err, errActualBudgetOffsiteSource)
		}
		return nil
	}); err != nil {
		return err
	}
	claimID := a.asset("claim")
	claim, err := c.get(ctx, "persistentvolumeclaim", ns, actualBudgetReplayClaim, true)
	if err != nil || claim != nil && benchmarkIdentity(claim) != claimID {
		return errors.Join(err, errActualBudgetOffsiteSource)
	}
	if claim != nil && value(claim, "metadata", "deletionTimestamp") == nil {
		if r.PV == (benchmarkResource{}) && text(claim, "status", "phase") == "Bound" {
			bound, err := j.readActualBudgetOffsiteRetirement(ctx, c, helper, assets)
			if err != nil || bound.Pod != (benchmarkResource{}) || bound.PV == (benchmarkResource{}) {
				return errors.Join(err, errActualBudgetOffsiteSource)
			}
			bound.Pod = r.Pod
			next := j.Attempt
			next.Recovery = &bound
			if err := j.replace(ctx, c, source, next); err != nil {
				return err
			}
			r = bound
		}
		if r.PV == (benchmarkResource{}) {
			if !prometheusPendingScratch(claim, assets.claim, claimID) || j.verifyActualBudgetOffsiteBackendAbsent(ctx, c) != nil {
				return errActualBudgetOffsiteSource
			}
			if err := c.deleteObserved(ctx, source, "/api/v1/namespaces/"+ns+"/persistentvolumeclaims/"+claimID.Name, claim); err != nil {
				return err
			}
		}
	}
	if r.PV != (benchmarkResource{}) {
		if err := j.reclaimInterruptedActualBudgetStorage(ctx, c, source, assets.claim); err != nil {
			return err
		}
	}
	return waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		item, err := c.get(ctx, "persistentvolumeclaim", ns, actualBudgetReplayClaim, true)
		if err != nil || item != nil {
			return errors.Join(err, errActualBudgetOffsiteSource)
		}
		return j.verifyActualBudgetOffsiteBackendAbsent(ctx, c)
	})
}

func (j actualBudgetOffsiteJournal) reclaimInterruptedActualBudgetStorage(ctx context.Context, c client, source string, desired object) error {
	a, r := j.Attempt, *j.Attempt.Recovery
	claim := a.asset("claim")
	storage := filesystemReplayStorage{
		Restore: a.asset("restore"), Pod: benchmarkResource{Name: a.Observation.Archived.Pod.Name, Namespace: claim.Namespace},
		Claim: claim, PV: r.PV, Volume: r.Volume,
	}
	read := func(ctx context.Context, policy string) (object, object, error) {
		match := func(o object) bool {
			return filesystemReplayBoundScratch(o, desired, claim, r.PV.Name, actualBudgetReplayClaim, actualBudgetReplayOwner)
		}
		return readFilesystemReplayDetachedScratch(ctx, c, storage, claim.Name, claim.Namespace, policy, match, errActualBudgetOffsiteSource)
	}
	return reclaimActualBudgetOffsiteScratch(ctx, c, source, storage, read,
		func(ctx context.Context) (time.Time, error) { return j.readActualBudgetOffsiteArchiveExpiry(ctx, c) })
}

func (j actualBudgetOffsiteJournal) readActualBudgetOffsiteArchiveExpiry(ctx context.Context, c client) (time.Time, error) {
	expiry, expired, err := j.readActualBudgetOffsiteRecoveryArchive(ctx, c)
	if expired {
		return time.Time{}, errors.New("the source archive expired and the replay claim may hold its only recoverable copy")
	}
	if err != nil {
		return time.Time{}, err
	}
	backup := j.Attempt.Observation.Backup
	repo, err := c.readActualBudgetOffsiteRepository(ctx)
	if err != nil || benchmarkIdentity(repo) != backup.Repository || !seedVeleroIdentity(repo) {
		return time.Time{}, errors.Join(err, errActualBudgetOffsiteSource)
	}
	repoSpec, err := seedSpecDigest(repo)
	if err != nil || repoSpec != backup.RepositorySpec {
		return time.Time{}, errors.Join(err, errActualBudgetOffsiteSource)
	}
	location, locationSpec, err := c.readRustFSBackupLocation(ctx, time.Now())
	if err != nil || location != backup.Location || locationSpec != backup.LocationSpec || !time.Now().Before(expiry) {
		return time.Time{}, errors.Join(err, errActualBudgetOffsiteSource)
	}
	return expiry, nil
}

func reclaimActualBudgetOffsiteScratch(ctx context.Context, c client, source string, storage filesystemReplayStorage,
	read func(context.Context, string) (object, object, error), archiveExpiry func(context.Context) (time.Time, error),
) error {
	if !stageResourceMatches(storage.Claim, actualBudgetReplayClaim, storage.Pod.Namespace) ||
		!stageResourceMatches(storage.PV, "pvc-"+storage.Claim.UID, "") ||
		!stageResourceMatches(storage.Volume, storage.PV.Name, "longhorn-system") {
		return errActualBudgetOffsiteSource
	}
	permit := func(ctx context.Context) (context.Context, context.CancelFunc, error) {
		expiry, err := archiveExpiry(ctx)
		if err != nil {
			return nil, nil, err
		}
		deadline, cancel := context.WithDeadline(ctx, expiry)
		return deadline, cancel, nil
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", storage.Claim.Namespace, storage.Claim.Name, true)
	if err != nil || claim != nil && benchmarkIdentity(claim) != storage.Claim {
		return errors.Join(err, errActualBudgetOffsiteSource)
	}
	// A failed, ambiguous or interrupted PVC deletion must leave a retained
	// backing volume. Only release the exact bound claim at this stage.
	if claim != nil && value(claim, "metadata", "deletionTimestamp") == nil {
		if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
			_, current, err := read(ctx, "Retain")
			if err == nil {
				claim = current
			}
			return err
		}); err != nil {
			return err
		}
		path := "/api/v1/namespaces/" + storage.Claim.Namespace + "/persistentvolumeclaims/" + storage.Claim.Name
		if err := writeFilesystemReplayScratch(ctx, permit, func(ctx context.Context) error {
			return c.deleteObserved(ctx, source, path, claim)
		}); err != nil {
			return err
		}
	}
	if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		current, err := c.get(ctx, "persistentvolumeclaim", storage.Claim.Namespace, storage.Claim.Name, true)
		if err != nil {
			return err
		}
		if current != nil {
			if benchmarkIdentity(current) != storage.Claim {
				return errors.Join(errReadinessTerminal, errActualBudgetOffsiteSource)
			}
			return errActualBudgetOffsiteSource
		}
		return nil
	}); err != nil {
		return err
	}
	var releasedPV object
	if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		var err error
		releasedPV, err = readReleasedActualBudgetOffsiteScratch(ctx, c, storage)
		return err
	}); err != nil {
		return err
	}
	// The production retry may see a released PV that already has the
	// previously authorized policy. That case needs only absence readback.
	if releasedPV != nil && text(releasedPV, "spec", "persistentVolumeReclaimPolicy") == "Retain" {
		if err := writeFilesystemReplayScratch(ctx, permit, func(ctx context.Context) error {
			if err := sourceCurrent(ctx, c.run, source); err != nil {
				return err
			}
			return patchFilesystemReplayReclaimPolicy(ctx, c, releasedPV, "Retain", "Delete")
		}); err != nil {
			return err
		}
	}
	resources := map[string]benchmarkResource{
		"PersistentVolumeClaim": storage.Claim, "PersistentVolume": storage.PV, "LonghornVolume": storage.Volume,
	}
	return waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		graph, err := readNativeRestoreStorageGraph(ctx, c)
		if err != nil {
			return err
		}
		return verifyNativeRestoreStorageAbsent(resources, graph)
	})
}

func readReleasedActualBudgetOffsiteScratch(ctx context.Context, c client, storage filesystemReplayStorage) (object, error) {
	claims, err := c.list(ctx, "persistentvolumeclaims", "*")
	if err != nil || claims == nil {
		return nil, errors.Join(err, errActualBudgetOffsiteSource)
	}
	for _, claim := range claims {
		if text(claim, "spec", "volumeName") == storage.PV.Name ||
			text(claim, "metadata", "name") == storage.Claim.Name && text(claim, "metadata", "namespace") == storage.Claim.Namespace {
			return nil, errors.Join(errReadinessTerminal, errActualBudgetOffsiteSource)
		}
	}
	pvs, err := c.list(ctx, "persistentvolumes", "")
	if err != nil || !recoveredStorageInventory(pvs, "v1", "PersistentVolume", "") {
		return nil, errors.Join(err, errActualBudgetOffsiteSource)
	}
	var selected object
	for _, pv := range pvs {
		id := benchmarkIdentity(pv)
		if id.Name != storage.PV.Name && text(pv, "spec", "csi", "volumeHandle") != storage.Volume.Name {
			continue
		}
		policy := text(pv, "spec", "persistentVolumeReclaimPolicy")
		if selected != nil || id != storage.PV || text(pv, "spec", "storageClassName") != "longhorn-v2" ||
			text(pv, "spec", "csi", "driver") != "driver.longhorn.io" || text(pv, "spec", "csi", "volumeHandle") != storage.Volume.Name ||
			text(pv, "spec", "claimRef", "uid") != storage.Claim.UID || text(pv, "spec", "claimRef", "name") != storage.Claim.Name ||
			text(pv, "spec", "claimRef", "namespace") != storage.Claim.Namespace || !providerRWOFilesystem(pv) ||
			(policy != "Retain" && policy != "Delete") {
			return nil, errors.Join(errReadinessTerminal, errActualBudgetOffsiteSource)
		}
		selected = pv
	}
	if selected != nil && (text(selected, "status", "phase") != "Released" ||
		(text(selected, "spec", "persistentVolumeReclaimPolicy") == "Retain" &&
			(value(selected, "metadata", "deletionTimestamp") != nil ||
				verifyFilesystemReplayDetached(ctx, c, storage, errActualBudgetOffsiteSource) != nil))) {
		return nil, errActualBudgetOffsiteSource
	}
	return selected, nil
}
