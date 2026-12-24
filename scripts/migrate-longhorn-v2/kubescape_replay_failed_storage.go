package main

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"time"
)

var errKubescapeReplayFailedScratchRetired = errors.New("the Kubescape archive could not be verified and the failed attempt's scratch resources were retired")

type kubescapeReplayFailure struct {
	Phase                     string
	Pod, Transfer, PV, Volume benchmarkResource
}

func (r kubescapeReplayRecord) validFailure(seen map[string]bool) bool {
	f := *r.Failure
	if r.Result != nil || r.Pending != "" || r.Retirement == "" || len(r.Assets) != len(kubescapeReplayRoles) {
		return false
	}
	switch f.Phase {
	case "FailedValidation":
		if f.Transfer != (benchmarkResource{}) || f.Pod != (benchmarkResource{}) {
			return false
		}
	case "PartiallyFailed", "Failed":
	case "Completed":
		if f.Transfer == (benchmarkResource{}) || f.Pod == (benchmarkResource{}) {
			return false
		}
	default:
		return false
	}
	none := benchmarkResource{}
	restore, claim := r.asset("restore"), r.asset("claim")
	if f.Pod != none && !stageResourceMatches(f.Pod, r.Archive.Source.Pod.Name, restore.Name) ||
		f.Transfer != none && (f.Pod == none || !stageResourceMatches(f.Transfer, f.Transfer.Name, "velero") || !kubeName.MatchString(f.Transfer.Name)) ||
		(f.PV == none) != (f.Volume == none) ||
		f.PV != none && (!stageResourceMatches(f.PV, "pvc-"+claim.UID, "") || !stageResourceMatches(f.Volume, f.PV.Name, "longhorn-system")) {
		return false
	}
	if a := r.Attachment; a != nil && (f.Pod != a.Pod || f.PV != a.PV || f.Volume != a.Volume || !r.validResult(maps.Clone(seen))) {
		return false
	}
	for _, id := range [...]benchmarkResource{
		r.Archive.Storage.Pod, r.Archive.Storage.Claim, r.Archive.Storage.PV, r.Archive.Storage.Volume, r.Archive.Source.Backup.Transfer,
	} {
		seen[id.UID] = true
	}
	for _, id := range [...]benchmarkResource{f.Pod, f.Transfer, f.PV, f.Volume} {
		if id != none {
			if seen[id.UID] {
				return false
			}
			seen[id.UID] = true
		}
	}
	return true
}

func (j *kubescapeReplayJournal) recordKubescapeReplayFailure(ctx context.Context, c client) error {
	if c.context != "admin@prod" || j.Record.Failure != nil || j.Record.Result != nil || j.Record.Retirement != "" {
		return errKubescapeReplayJournal
	}
	ctx, cancel := context.WithDeadline(ctx, j.Record.Archive.Expires)
	defer cancel()
	assets, err := j.Record.replayAssets()
	if err != nil {
		return err
	}
	var failure kubescapeReplayFailure
	if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		var err error
		failure, err = j.readKubescapeReplayFailure(ctx, c, assets)
		return err
	}); err != nil {
		return err
	}
	if err := j.allowKubescapeRetirementWrite(ctx, c); err != nil {
		return err
	}
	executor, err := j.execution()
	if err != nil {
		return err
	}
	runtime, err := captureNativeRestoreVelero(ctx, c, executor.Source)
	if err != nil || runtime != j.Record.Runtime {
		return errors.Join(err, errKubescapeReplayReadback)
	}
	latest, err := j.readKubescapeReplayFailure(ctx, c, assets)
	if err != nil || latest != failure {
		return errors.Join(err, errKubescapeReplayReadback)
	}
	next := j.Record
	next.Failure = &failure
	next.Retirement = kubescapeRetireVerifier
	return j.replace(ctx, c, next)
}

func (j kubescapeReplayJournal) readKubescapeReplayFailure(ctx context.Context, c client, assets kubescapeReplayAssets) (kubescapeReplayFailure, error) {
	var zero kubescapeReplayFailure
	r := j.Record
	storage := filesystemReplayStorage{Restore: r.asset("restore"), Claim: r.asset("claim")}
	restore, err := c.get(ctx, "restores.velero.io", storage.Restore.Namespace, storage.Restore.Name, false)
	if err != nil {
		return zero, err
	}
	pods, err := c.list(ctx, "pods", storage.Restore.Name)
	if err != nil || pods == nil || !recoveredStorageInventory(pods, "v1", "Pod", storage.Restore.Name) || len(pods) > 1 {
		return zero, errors.Join(err, errKubescapeReplayReadback)
	}
	var pod object
	if len(pods) == 1 {
		pod = pods[0]
		if err := j.verifyKubescapeFailurePodShape(ctx, c, assets, pod); err != nil {
			return zero, err
		}
		storage.Pod = benchmarkIdentity(pod)
	}
	phase := text(restore, "status", "phase")
	if phase == "Completed" && text(pod, "status", "phase") != "Failed" {
		return zero, errKubescapeReplayReadback
	}
	if a := r.Attachment; a != nil {
		if pod != nil && storage.Pod != a.Pod {
			return zero, errKubescapeReplayReadback
		}
		storage.Pod = a.Pod
	}
	transfer, err := c.readKubescapeFailedTransfer(ctx, r, assets, restore, storage)
	if err != nil {
		return zero, err
	}
	if transfer != nil && storage.Pod == (benchmarkResource{}) {
		storage.Pod = kubescapeTransferPod(transfer)
	}
	failure := kubescapeReplayFailure{Phase: phase, Pod: storage.Pod, Transfer: benchmarkIdentity(transfer)}
	if err := verifyKubescapeTransferExposureAbsent(ctx, c, failure.Transfer); err != nil {
		return zero, err
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", storage.Claim.Namespace, storage.Claim.Name, true)
	if err != nil || claim != nil && benchmarkIdentity(claim) != storage.Claim {
		return zero, errors.Join(err, errKubescapeReplayReadback)
	}
	if claim == nil || text(claim, "status", "phase") == "Pending" {
		if !prometheusUnprovisionedReplayScratch(claim, assets.Restore.claim, storage.Claim, pod) {
			return zero, errKubescapeReplayReadback
		}
		return failure, verifyFilesystemReplayBackendAbsent(ctx, c, storage.Claim.Namespace, storage.Claim, errKubescapeReplayReadback)
	}
	pvName := "pvc-" + storage.Claim.UID
	pv, err := c.get(ctx, "persistentvolume", "", pvName, false)
	if err != nil {
		return zero, err
	}
	volume, err := c.get(ctx, "volumes.longhorn.io", "longhorn-system", pvName, false)
	if err != nil {
		return zero, err
	}
	if !filesystemReplayBoundScratch(claim, assets.Restore.claim, storage.Claim, pvName, kubescapeReplayClaim, kubescapeReplayOwner) ||
		!filesystemReplayAllocationMatches(r.Request.Run, storage.Claim.Namespace, kubescapeReplayClaim, kubescapeReplayOwner,
			claim, pv, volume, assets.Restore.claim, "Retain") {
		return zero, errKubescapeReplayReadback
	}
	failure.PV, failure.Volume = benchmarkIdentity(pv), benchmarkIdentity(volume)
	return failure, nil
}

func (j kubescapeReplayJournal) verifyKubescapeFailurePodShape(ctx context.Context, c client, assets kubescapeReplayAssets, pod object) error {
	id, restore := benchmarkIdentity(pod), j.Record.asset("restore")
	if !stageResourceMatches(id, j.Record.Archive.Source.Pod.Name, restore.Name) || !recoveredNativeObject(pod, "v1", "Pod", restore.Name) ||
		text(pod, "spec", "serviceAccountName") != "default" {
		return errKubescapeReplayReadback
	}
	hostname := text(pod, "spec", "nodeName")
	if hostname != "" {
		node, err := c.get(ctx, "node", "", hostname, false)
		if err != nil || !kubescapeReplayPodMatches(pod, node, id, restore, assets) {
			return errors.Join(err, errKubescapeReplayReadback)
		}
		return nil
	}
	desired := assets.verifierPod(id.Name, restore)
	if !reflect.DeepEqual(value(pod, "spec", "nodeSelector"), value(desired, "spec", "nodeSelector")) ||
		!matchStorageCopyVolumePodShape(pod, desired, restore.Name, kubescapeReplayOwner) {
		return errKubescapeReplayReadback
	}
	return nil
}

func (j kubescapeReplayJournal) verifyKubescapeReplayFailureQuiescent(ctx context.Context, c client, assets kubescapeReplayAssets,
	storage filesystemReplayStorage, restore object,
) error {
	failure := *j.Record.Failure
	if text(restore, "status", "phase") != failure.Phase {
		return errKubescapeReplayReadback
	}
	actual, err := c.readKubescapeFailedTransfer(ctx, j.Record, assets, restore, storage)
	if err != nil || benchmarkIdentity(actual) != failure.Transfer {
		return errors.Join(err, errKubescapeReplayReadback)
	}
	return verifyKubescapeTransferExposureAbsent(ctx, c, failure.Transfer)
}

func (j kubescapeReplayJournal) recheckKubescapeFailureBeforeStorageWrite(ctx context.Context, c client, assets kubescapeReplayAssets,
	storage filesystemReplayStorage,
) error {
	restore, err := c.get(ctx, "restores.velero.io", storage.Restore.Namespace, storage.Restore.Name, false)
	if err != nil {
		return err
	}
	return j.verifyKubescapeReplayFailureQuiescent(ctx, c, assets, storage, restore)
}
