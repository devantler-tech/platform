package main

import (
	"context"
	"errors"
	"strconv"
	"time"
)

type kubescapeReplayAttachment struct {
	Pod, Node, PV, Volume benchmarkResource
}

func (r kubescapeReplayRecord) validResult(seen map[string]bool) bool {
	if r.Attachment == nil {
		return r.Result == nil
	}
	a := *r.Attachment
	restore, claim := r.asset("restore"), r.asset("claim")
	if len(r.Assets) != len(kubescapeReplayRoles) || r.Pending != "" ||
		!stageResourceMatches(a.Pod, r.Archive.Source.Pod.Name, restore.Name) ||
		!kubeName.MatchString(a.Node.Name) || !stageResourceMatches(a.Node, a.Node.Name, "") ||
		!stageResourceMatches(a.PV, "pvc-"+claim.UID, "") ||
		!stageResourceMatches(a.Volume, a.PV.Name, "longhorn-system") ||
		a.Pod.UID == r.Archive.Storage.Pod.UID || claim.UID == r.Archive.Storage.Claim.UID ||
		a.PV.UID == r.Archive.Storage.PV.UID || a.Volume.UID == r.Archive.Storage.Volume.UID {
		return false
	}
	for _, id := range [...]benchmarkResource{a.Pod, a.Node, a.PV, a.Volume} {
		if seen[id.UID] {
			return false
		}
		seen[id.UID] = true
	}
	return r.Result == nil || kubeName.MatchString(r.Result.Name) &&
		stageResourceMatches(*r.Result, r.Result.Name, "velero") && !seen[r.Result.UID] &&
		r.Result.UID != r.Archive.Source.Backup.Transfer.UID
}

func runKubescapeReplay(ctx context.Context, c client, request kubescapeReplayRequest) (kubescapeReplayJournal, error) {
	j, err := startKubescapeReplayRestore(ctx, c, request)
	if err != nil {
		return j, err
	}
	err = j.finishKubescapeReplay(ctx, c)
	return j, err
}

func (j *kubescapeReplayJournal) finishKubescapeReplay(ctx context.Context, c client) error {
	if j.Record.Result == nil && j.Record.Failure == nil {
		err := j.recordRestoreProof(ctx, c)
		if errors.Is(err, errKubescapeReplayFailedTransferTerminal) {
			err = j.recordKubescapeReplayFailure(ctx, c)
		}
		if err != nil {
			return err
		}
	}
	if err := j.retireKubescapeReplayStorage(ctx, c); err != nil {
		return err
	}
	if err := j.retireKubescapeReplayControls(ctx, c); err != nil {
		return err
	}
	if j.Record.Failure != nil {
		return errKubescapeReplayFailedScratchRetired
	}
	return nil
}

func (j *kubescapeReplayJournal) recordRestoreProof(ctx context.Context, c client) error {
	if c.context != "admin@prod" || j.Record.Result != nil || j.Record.Failure != nil || j.Record.asset("restore").UID == "" {
		return errKubescapeReplayJournal
	}
	if _, err := j.readback(ctx, c); err != nil {
		return err
	}
	executor, err := j.execution()
	if err != nil {
		return err
	}
	assets, err := j.Record.replayAssets()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithDeadline(ctx, j.Record.Archive.Expires)
	defer cancel()
	var transfer benchmarkResource
	err = waitReadyWithin(ctx, 75*time.Minute, func(ctx context.Context) error {
		var err error
		transfer, err = j.readRestoreResult(ctx, c, assets)
		return err
	})
	if err != nil {
		return err
	}
	if err := c.verifyKubescapeReplayArchive(ctx, j.Record.Archive); err != nil {
		return err
	}
	runtime, err := captureNativeRestoreVelero(ctx, c, executor.Source)
	if err != nil || runtime != j.Record.Runtime {
		return errors.Join(err, errKubescapeReplayReadback)
	}
	if err := c.verifyStorageMigrationRelease(ctx, executor.PlatformDigest); err != nil {
		return err
	}
	fence := benchmarkFenceReceipt{PolicyUID: j.Record.asset("policy").UID, BindingUID: j.Record.asset("binding").UID}
	if _, err := observeBenchmarkReferenceFence(ctx, c, assets.Policy, fence); err != nil {
		return err
	}
	// Rebind the completed result after the archive, policy and runtime reads
	// so an intervening replacement cannot acquire a proof.
	current, err := j.readRestoreResult(ctx, c, assets)
	if err != nil || current != transfer {
		return errors.Join(err, errKubescapeReplayReadback)
	}
	next := j.Record
	next.Result = &transfer
	return j.replace(ctx, c, next)
}

func (j *kubescapeReplayJournal) readRestoreResult(ctx context.Context, c client, assets kubescapeReplayAssets) (benchmarkResource, error) {
	var zero benchmarkResource
	r := j.Record
	restoreID, claimID := r.asset("restore"), r.asset("claim")
	restore, err := c.get(ctx, "restores.velero.io", restoreID.Namespace, restoreID.Name, false)
	if err != nil {
		return zero, err
	}
	if !filesystemReplayRestoreMatches(restore, assets.Restore.restore, restoreID, kubescapeReplayOwner, r.Request.Run) {
		return zero, errors.Join(errReadinessTerminal, errKubescapeReplayReadback)
	}
	phase := text(restore, "status", "phase")
	switch phase {
	case "FailedValidation", "PartiallyFailed", "Failed":
		storage := filesystemReplayStorage{Restore: restoreID, Claim: claimID}
		if r.Attachment != nil {
			storage.Pod = r.Attachment.Pod
		}
		if _, err := c.readKubescapeFailedTransfer(ctx, r, assets, restore, storage); err != nil {
			return zero, errors.Join(errReadinessTerminal, err)
		}
		return zero, errors.Join(errReadinessTerminal, errKubescapeReplayFailedTransferTerminal)
	}
	if oldOpenBaoAuditRestoreFinished(phase) && cleanVeleroResult(restore) != nil {
		return zero, errors.Join(errReadinessTerminal, errKubescapeReplayReadback)
	}
	pod, err := c.get(ctx, "pod", restoreID.Name, r.Archive.Source.Pod.Name, true)
	if err != nil || pod == nil || text(pod, "spec", "nodeName") == "" {
		return zero, errors.Join(err, errKubescapeReplayReadback)
	}
	podID := benchmarkIdentity(pod)
	node, err := c.get(ctx, "node", "", text(pod, "spec", "nodeName"), false)
	if err != nil {
		return zero, err
	}
	if !kubescapeReplayPodMatches(pod, node, podID, restoreID, assets) {
		return zero, errors.Join(errReadinessTerminal, errKubescapeReplayReadback)
	}
	if text(pod, "status", "phase") == "Failed" {
		if phase == "Completed" {
			storage := filesystemReplayStorage{Restore: restoreID, Pod: podID, Claim: claimID}
			if _, err := c.readKubescapeFailedTransfer(ctx, r, assets, restore, storage); err == nil {
				return zero, errors.Join(errReadinessTerminal, errKubescapeReplayFailedTransferTerminal)
			}
		}
		return zero, errors.Join(errReadinessTerminal, errKubescapeReplayReadback)
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", claimID.Namespace, claimID.Name, false)
	if err != nil {
		return zero, err
	}
	if benchmarkIdentity(claim) != claimID {
		return zero, errors.Join(errReadinessTerminal, errKubescapeReplayReadback)
	}
	if j.Record.Attachment == nil {
		pv, volume, err := readKubescapeProofAttachment(ctx, c, r, assets, restore, pod, node, claim)
		if err != nil {
			return zero, err
		}
		next := j.Record
		next.Attachment = &kubescapeReplayAttachment{Pod: podID, Node: benchmarkIdentity(node), PV: pv, Volume: volume}
		if err := j.replace(ctx, c, next); err != nil {
			return zero, errors.Join(errReadinessTerminal, err)
		}
	}
	attachment := *j.Record.Attachment
	if attachment.Pod != podID || attachment.Node != benchmarkIdentity(node) {
		return zero, errors.Join(errReadinessTerminal, errKubescapeReplayReadback)
	}
	if phase != "Completed" || text(pod, "status", "phase") != "Succeeded" {
		return zero, errKubescapeReplayReadback
	}
	return readKubescapeCompletedVerifier(ctx, c, j.Record, assets, restore, pod, node, claim)
}

func readKubescapeProofAttachment(ctx context.Context, c client, r kubescapeReplayRecord,
	assets kubescapeReplayAssets, restore, pod, node, claim object,
) (benchmarkResource, benchmarkResource, error) {
	size := text(assets.Restore.claim, "spec", "resources", "requests", "storage")
	if pv, volume, err := readQualifiedV2Attachment(ctx, c, claim, text(pod, "spec", "nodeName"), r.asset("restore").Name,
		size, strconv.FormatUint(providerVolumeBytes(size), 10), r.Storage.Disks, errKubescapeReplayReadback); err == nil ||
		text(restore, "status", "phase") != "Completed" || text(pod, "status", "phase") != "Succeeded" {
		return pv, volume, err
	}

	// A completed verifier cannot reattach its claim after an interrupted
	// workflow. Establish its result and detached storage before journaling.
	var zero benchmarkResource
	claimID := r.asset("claim")
	if benchmarkIdentity(claim) != claimID {
		return zero, zero, errKubescapeReplayReadback
	}
	name := "pvc-" + claimID.UID
	pv, err := c.get(ctx, "persistentvolume", "", name, false)
	if err != nil {
		return zero, zero, err
	}
	volume, err := c.get(ctx, "volumes.longhorn.io", "longhorn-system", name, false)
	if err != nil {
		return zero, zero, err
	}
	pvID, volumeID := benchmarkIdentity(pv), benchmarkIdentity(volume)
	if !filesystemReplayAllocationMatches(r.Request.Run, claimID.Namespace, kubescapeReplayClaim, kubescapeReplayOwner,
		claim, pv, volume, assets.Restore.claim, "Retain") {
		return zero, zero, errKubescapeReplayReadback
	}
	replicas, err := c.list(ctx, "replicas.longhorn.io", "longhorn-system")
	if err != nil || !recoveredStorageInventory(replicas, "longhorn.io/v1beta2", "Replica", "longhorn-system") ||
		!healthyStoppedV2Copies(volume, replicas, r.Storage.Disks) {
		return zero, zero, errors.Join(err, errKubescapeReplayReadback)
	}
	r.Attachment = &kubescapeReplayAttachment{Pod: benchmarkIdentity(pod), Node: benchmarkIdentity(node), PV: pvID, Volume: volumeID}
	if _, err := readKubescapeCompletedVerifier(ctx, c, r, assets, restore, pod, node, claim); err != nil {
		return zero, zero, err
	}
	if err := verifyReplayVolumeDetached(ctx, c, pvID, volumeID, errKubescapeReplayReadback); err != nil {
		return zero, zero, err
	}
	return pvID, volumeID, nil
}

func readKubescapeCompletedVerifier(ctx context.Context, c client, r kubescapeReplayRecord,
	assets kubescapeReplayAssets, restore, pod, node, claim object,
) (benchmarkResource, error) {
	var zero benchmarkResource
	if r.Attachment == nil {
		return zero, errKubescapeReplayReadback
	}
	a := *r.Attachment
	restoreID, claimID, witnessID := r.asset("restore"), r.asset("claim"), r.asset("witness")
	pv, err := c.get(ctx, "persistentvolume", "", a.PV.Name, false)
	if err != nil {
		return zero, err
	}
	volume, err := c.get(ctx, "volumes.longhorn.io", "longhorn-system", a.Volume.Name, false)
	if err != nil {
		return zero, err
	}
	if benchmarkIdentity(pv) != a.PV || benchmarkIdentity(volume) != a.Volume ||
		!filesystemReplayAllocationMatches(r.Request.Run, restoreID.Name, kubescapeReplayClaim, kubescapeReplayOwner,
			claim, pv, volume, assets.Restore.claim, "Retain") {
		return zero, errors.Join(errReadinessTerminal, errKubescapeReplayReadback)
	}
	witness, err := c.get(ctx, "configmap", witnessID.Namespace, witnessID.Name, false)
	if err != nil {
		return zero, err
	}
	transfers, err := c.list(ctx, "podvolumerestores.velero.io", "velero")
	if err != nil {
		return zero, err
	}
	log, err := c.kubectl(ctx, nil, "logs", a.Pod.Name, "--namespace="+a.Pod.Namespace, "--container=verify", "--limit-bytes=512")
	if err != nil {
		return zero, err
	}
	ids := kubescapeReplayIdentity{Restore: restoreID, Pod: a.Pod, Claim: claimID, Witness: witnessID}
	digest := kubescapeVerifierRepository + r.Request.Verifier.Manifest
	transfer, err := qualifyKubescapeReplayReadback(r.Request.Run, r.Archive.Source, ids, assets,
		digest, restore, pod, node, witness, transfers, log)
	if err != nil {
		return zero, err
	}
	after, err := c.get(ctx, "pod", a.Pod.Namespace, a.Pod.Name, false)
	if err != nil || benchmarkIdentity(after) != a.Pod ||
		text(after, "metadata", "resourceVersion") != text(pod, "metadata", "resourceVersion") {
		return zero, errors.Join(err, errKubescapeReplayReadback)
	}
	return transfer, nil
}
