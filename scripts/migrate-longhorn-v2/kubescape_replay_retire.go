package main

import (
	"context"
	"errors"
	"time"
)

const (
	kubescapeRetireVerifier = "retire-verifier"
	kubescapeReleaseScratch = "release-claim"
	kubescapeReclaimScratch = "reclaim-released-volume"
	kubescapeScratchRetired = "storage-retired"
)

func (j *kubescapeReplayJournal) retireKubescapeReplayStorage(ctx context.Context, c client) error {
	if c.context != "admin@prod" || j.Record.Result == nil && j.Record.Failure == nil {
		return errKubescapeReplayJournal
	}
	if _, err := j.readback(ctx, c); err != nil {
		return err
	}
	if j.Record.Retirement == kubescapeScratchRetired || j.Record.Retirement == kubescapeRetireControls ||
		j.Record.Retirement == kubescapeRetireFence || j.Record.Retirement == kubescapeReplayRetired {
		return verifyKubescapeScratchAbsent(ctx, c, j.Record.scratch())
	}
	assets, err := j.Record.replayAssets()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithDeadline(ctx, j.Record.Archive.Expires)
	defer cancel()
	storage := j.Record.scratch()
	if j.Record.Retirement == "" {
		if j.Record.Result == nil {
			return errKubescapeReplayJournal
		}
		transfer, err := j.readRestoreResult(ctx, c, assets)
		if err != nil || transfer != *j.Record.Result {
			return errors.Join(err, errKubescapeReplayReadback)
		}
		if err := j.setKubescapeRetirement(ctx, c, kubescapeRetireVerifier); err != nil {
			return err
		}
	}
	if j.Record.Retirement == kubescapeRetireVerifier {
		if err := j.removeKubescapeVerifier(ctx, c, assets, storage); err != nil {
			return err
		}
		if err := j.setKubescapeRetirement(ctx, c, kubescapeReleaseScratch); err != nil {
			return err
		}
	}
	if j.Record.Retirement == kubescapeReleaseScratch {
		if err := j.releaseKubescapeScratchClaim(ctx, c, assets, storage); err != nil {
			return err
		}
		if err := j.setKubescapeRetirement(ctx, c, kubescapeReclaimScratch); err != nil {
			return err
		}
	}
	if j.Record.Retirement != kubescapeReclaimScratch {
		return errKubescapeReplayJournal
	}
	if j.Record.Failure != nil {
		if err := j.recheckKubescapeFailureBeforeStorageWrite(ctx, c, assets, storage); err != nil {
			return err
		}
	}
	if storage.PV.UID != "" {
		pv, err := readReleasedKubescapeScratch(ctx, c, storage, true)
		if err != nil {
			return err
		}
		if pv != nil && text(pv, "spec", "persistentVolumeReclaimPolicy") == "Retain" {
			if err := j.allowKubescapeRetirementWrite(ctx, c); err != nil {
				return err
			}
			executor, err := j.execution()
			if err != nil {
				return err
			}
			if err := sourceCurrent(ctx, c.run, executor.Source); err != nil {
				return err
			}
			if err := patchFilesystemReplayReclaimPolicy(ctx, c, pv, "Retain", "Delete"); err != nil {
				return err
			}
		}
	}
	if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		return verifyKubescapeScratchAbsent(ctx, c, storage)
	}); err != nil {
		return err
	}
	if err := j.allowKubescapeRetirementWrite(ctx, c); err != nil {
		return err
	}
	return j.setKubescapeRetirement(ctx, c, kubescapeScratchRetired)
}

func (r kubescapeReplayRecord) scratch() filesystemReplayStorage {
	if f := r.Failure; f != nil {
		restore := r.asset("restore")
		pod := f.Pod
		if pod.UID == "" {
			pod = benchmarkResource{Name: r.Archive.Source.Pod.Name, Namespace: restore.Name}
		}
		return filesystemReplayStorage{Restore: restore, Pod: pod, Claim: r.asset("claim"), PV: f.PV, Volume: f.Volume}
	}
	a := r.Attachment
	return filesystemReplayStorage{Restore: r.asset("restore"), Pod: a.Pod, Claim: r.asset("claim"), PV: a.PV, Volume: a.Volume}
}

func (j *kubescapeReplayJournal) setKubescapeRetirement(ctx context.Context, c client, phase string) error {
	var allowed string
	switch j.Record.Retirement {
	case "":
		allowed = kubescapeRetireVerifier
	case kubescapeRetireVerifier:
		allowed = kubescapeReleaseScratch
	case kubescapeReleaseScratch:
		allowed = kubescapeReclaimScratch
	case kubescapeReclaimScratch:
		allowed = kubescapeScratchRetired
	case kubescapeScratchRetired:
		allowed = kubescapeRetireControls
	case kubescapeRetireControls:
		allowed = kubescapeRetireFence
	case kubescapeRetireFence:
		allowed = kubescapeReplayRetired
	}
	if allowed == "" || phase != allowed || j.Record.Result == nil && j.Record.Failure == nil {
		return errKubescapeReplayJournal
	}
	next := j.Record
	next.Retirement = phase
	return j.replace(ctx, c, next)
}

func (j kubescapeReplayJournal) allowKubescapeRetirementWrite(ctx context.Context, c client) error {
	executor, err := j.execution()
	if err != nil {
		return err
	}
	if err := c.verifyKubescapeReplayArchive(ctx, j.Record.Archive); err != nil {
		return err
	}
	if err := c.verifyStorageMigrationRelease(ctx, executor.PlatformDigest); err != nil {
		return err
	}
	assets, err := j.Record.replayAssets()
	if err != nil {
		return err
	}
	receipt := benchmarkFenceReceipt{PolicyUID: j.Record.asset("policy").UID, BindingUID: j.Record.asset("binding").UID}
	_, err = observeBenchmarkReferenceFence(ctx, c, assets.Policy, receipt)
	return err
}

func (j kubescapeReplayJournal) removeKubescapeVerifier(ctx context.Context, c client, assets kubescapeReplayAssets, storage filesystemReplayStorage) error {
	if j.Record.Failure != nil {
		if err := j.recheckKubescapeFailureBeforeStorageWrite(ctx, c, assets, storage); err != nil {
			return err
		}
	}
	pod, err := c.get(ctx, "pod", storage.Pod.Namespace, storage.Pod.Name, true)
	if err != nil || pod != nil && benchmarkIdentity(pod) != storage.Pod {
		return errors.Join(err, errKubescapeReplayReadback)
	}
	if pod != nil && value(pod, "metadata", "deletionTimestamp") == nil {
		if j.Record.Failure != nil {
			if err := j.verifyKubescapeFailurePodShape(ctx, c, assets, pod); err != nil {
				return err
			}
		} else {
			node, err := c.get(ctx, "node", "", j.Record.Attachment.Node.Name, false)
			ids := kubescapeReplayIdentity{Restore: storage.Restore, Pod: storage.Pod}
			image := kubescapeVerifierRepository + j.Record.Request.Verifier.Manifest
			if err != nil || benchmarkIdentity(node) != j.Record.Attachment.Node ||
				!kubescapeReplayVerifierCompleted(pod, node, ids, assets, image) {
				return errors.Join(err, errKubescapeReplayReadback)
			}
		}
		if err := j.allowKubescapeRetirementWrite(ctx, c); err != nil {
			return err
		}
		path := "/api/v1/namespaces/" + storage.Pod.Namespace + "/pods/" + storage.Pod.Name
		executor, err := j.execution()
		if err != nil {
			return err
		}
		if err := c.deleteObserved(ctx, executor.Source, path, pod); err != nil {
			return err
		}
	}
	return waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		if storage.PV.UID == "" {
			current, err := c.get(ctx, "pod", storage.Pod.Namespace, storage.Pod.Name, true)
			if err != nil || current != nil {
				return errors.Join(err, errKubescapeReplayReadback)
			}
			return verifyFilesystemReplayBackendAbsent(ctx, c, storage.Claim.Namespace, storage.Claim, errKubescapeReplayReadback)
		}
		return verifyFilesystemReplayDetached(ctx, c, storage, errKubescapeReplayReadback)
	})
}

func (j kubescapeReplayJournal) releaseKubescapeScratchClaim(ctx context.Context, c client, assets kubescapeReplayAssets, storage filesystemReplayStorage) error {
	if j.Record.Failure != nil {
		if err := j.recheckKubescapeFailureBeforeStorageWrite(ctx, c, assets, storage); err != nil {
			return err
		}
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", storage.Claim.Namespace, storage.Claim.Name, true)
	if err != nil || claim != nil && benchmarkIdentity(claim) != storage.Claim {
		return errors.Join(err, errKubescapeReplayReadback)
	}
	if claim != nil && value(claim, "metadata", "deletionTimestamp") == nil {
		if storage.PV.UID == "" {
			if !prometheusPendingScratch(claim, assets.Restore.claim, storage.Claim) {
				return errKubescapeReplayReadback
			}
			if err := verifyFilesystemReplayBackendAbsent(ctx, c, storage.Claim.Namespace, storage.Claim, errKubescapeReplayReadback); err != nil {
				return err
			}
		} else {
			match := func(o object) bool {
				return filesystemReplayBoundScratch(o, assets.Restore.claim, storage.Claim, storage.PV.Name, kubescapeReplayClaim, kubescapeReplayOwner)
			}
			_, claim, err = readFilesystemReplayDetachedScratch(ctx, c, storage, kubescapeReplayClaim, storage.Claim.Namespace,
				"Retain", match, errKubescapeReplayReadback)
			if err != nil {
				return err
			}
		}
		if err := j.allowKubescapeRetirementWrite(ctx, c); err != nil {
			return err
		}
		if err := verifyNoKubescapeScratchConsumers(ctx, c, storage); err != nil {
			return err
		}
		path := "/api/v1/namespaces/" + storage.Claim.Namespace + "/persistentvolumeclaims/" + storage.Claim.Name
		executor, err := j.execution()
		if err != nil {
			return err
		}
		if err := c.deleteObserved(ctx, executor.Source, path, claim); err != nil {
			return err
		}
	}
	return waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		current, err := c.get(ctx, "persistentvolumeclaim", storage.Claim.Namespace, storage.Claim.Name, true)
		if err != nil {
			return err
		}
		if current != nil {
			if benchmarkIdentity(current) != storage.Claim {
				return errors.Join(errReadinessTerminal, errKubescapeReplayReadback)
			}
			return errKubescapeReplayReadback
		}
		if storage.PV.UID == "" {
			return verifyKubescapeScratchAbsent(ctx, c, storage)
		}
		_, err = readReleasedKubescapeScratch(ctx, c, storage, false)
		return err
	})
}

func readReleasedKubescapeScratch(ctx context.Context, c client, storage filesystemReplayStorage, reclaimStarted bool) (object, error) {
	if err := verifyNoKubescapeScratchClaims(ctx, c, storage); err != nil {
		return nil, err
	}
	if err := verifyNoKubescapeScratchConsumers(ctx, c, storage); err != nil {
		return nil, err
	}
	pvs, err := c.list(ctx, "persistentvolumes", "")
	if err != nil || pvs == nil || !recoveredStorageInventory(pvs, "v1", "PersistentVolume", "") {
		return nil, errors.Join(err, errKubescapeReplayReadback)
	}
	var selected object
	for _, pv := range pvs {
		id := benchmarkIdentity(pv)
		if id.Name != storage.PV.Name && text(pv, "spec", "csi", "volumeHandle") != storage.Volume.Name {
			continue
		}
		if selected != nil || !matchesReleasedKubescapeScratch(pv, storage, reclaimStarted) {
			return nil, errors.Join(errReadinessTerminal, errKubescapeReplayReadback)
		}
		selected = pv
	}
	if selected == nil && !reclaimStarted {
		return nil, errors.Join(errReadinessTerminal, errKubescapeReplayReadback)
	}
	if selected != nil {
		if text(selected, "status", "phase") != "Released" {
			return nil, errKubescapeReplayReadback
		}
		if text(selected, "spec", "persistentVolumeReclaimPolicy") == "Retain" &&
			(value(selected, "metadata", "deletionTimestamp") != nil ||
				verifyFilesystemReplayDetached(ctx, c, storage, errKubescapeReplayReadback) != nil) {
			return nil, errKubescapeReplayReadback
		}
	}
	return selected, nil
}

func matchesReleasedKubescapeScratch(pv object, storage filesystemReplayStorage, reclaimStarted bool) bool {
	policy := text(pv, "spec", "persistentVolumeReclaimPolicy")
	return benchmarkIdentity(pv) == storage.PV &&
		text(pv, "spec", "claimRef", "uid") == storage.Claim.UID &&
		text(pv, "spec", "claimRef", "name") == storage.Claim.Name &&
		text(pv, "spec", "claimRef", "namespace") == storage.Claim.Namespace &&
		text(pv, "spec", "storageClassName") == "longhorn-v2" && providerRWOFilesystem(pv) &&
		text(pv, "spec", "csi", "driver") == "driver.longhorn.io" &&
		text(pv, "spec", "csi", "volumeHandle") == storage.Volume.Name &&
		(policy == "Retain" || reclaimStarted && policy == "Delete")
}

func verifyNoKubescapeScratchClaims(ctx context.Context, c client, storage filesystemReplayStorage) error {
	claims, err := c.list(ctx, "persistentvolumeclaims", "*")
	if err != nil || claims == nil {
		return errors.Join(err, errKubescapeReplayReadback)
	}
	for _, claim := range claims {
		id := benchmarkIdentity(claim)
		if id.UID == storage.Claim.UID || id.Name == storage.Claim.Name && id.Namespace == storage.Claim.Namespace ||
			storage.PV.Name != "" && text(claim, "spec", "volumeName") == storage.PV.Name {
			return errors.Join(errReadinessTerminal, errKubescapeReplayReadback)
		}
	}
	return nil
}

func verifyNoKubescapeScratchConsumers(ctx context.Context, c client, storage filesystemReplayStorage) error {
	pods, err := c.list(ctx, "pods", storage.Claim.Namespace)
	if err != nil || pods == nil || !recoveredStorageInventory(pods, "v1", "Pod", storage.Claim.Namespace) {
		return errors.Join(err, errKubescapeReplayReadback)
	}
	for _, pod := range pods {
		if podReferencesClaim(pod, storage.Claim.Name) {
			return errors.Join(errReadinessTerminal, errKubescapeReplayReadback)
		}
	}
	return nil
}

func verifyKubescapeScratchAbsent(ctx context.Context, c client, storage filesystemReplayStorage) error {
	if err := verifyNoKubescapeScratchClaims(ctx, c, storage); err != nil {
		return err
	}
	if storage.PV.UID == "" {
		return verifyFilesystemReplayBackendAbsent(ctx, c, storage.Claim.Namespace, storage.Claim, errKubescapeReplayReadback)
	}
	graph, err := readNativeRestoreStorageGraph(ctx, c)
	if err != nil {
		return err
	}
	return verifyNativeRestoreStorageAbsent(map[string]benchmarkResource{
		"PersistentVolumeClaim": storage.Claim, "PersistentVolume": storage.PV, "LonghornVolume": storage.Volume,
	}, graph)
}
