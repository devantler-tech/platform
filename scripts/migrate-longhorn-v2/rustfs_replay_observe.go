package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"time"
)

// The serving claim was grown in place twice.
const (
	rustFSExpandedSize = "20Gi"
	rustFSGrownSize    = "30Gi"
)

func rustFSReviewedExpansion(size string) bool {
	return size == rustFSExpandedSize || size == rustFSGrownSize
}

type rustFSReplayObservation struct {
	CopyJournal, Claim, Pod benchmarkResource
	Archive                 rustFSReplayScope
	ObjectWitness           string
}

func rustFSReplayClaimCapacity(claim object, stage rustFSStageRecord) (string, string, error) {
	size := text(claim, "status", "capacity", "storage")
	if (size != rustFSSize && !rustFSReviewedExpansion(size)) || !rustFSAdoptedClaimAtCapacity(claim, stage, size) {
		return "", "", errRustFSReplayScope
	}
	return size, strconv.FormatUint(providerVolumeBytes(size), 10), nil
}

func (o rustFSReplayObservation) confirmation() (string, error) {
	if o.Archive.capacityBytes() == 0 {
		return "", errRustFSReplayScope
	}
	raw, err := json.Marshal(o)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}

func (c client) observeRustFSV2Replay(ctx context.Context, run, source, copyRun string) (rustFSReplayObservation, string, error) {
	var zero rustFSReplayObservation
	if c.context != "admin@prod" || !validBenchmarkOwner(run, source) || !validCanonicalRunID(copyRun) || run == copyRun ||
		sourceCurrent(ctx, c.run, source) != nil {
		return zero, "", errRustFSReplayScope
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	storage, err := (temporaryV2Activation{c: c, source: source, owner: run, pools: c.inventoryPools}).observeRecoveryStorage(ctx, nil)
	if err != nil {
		return zero, "", err
	}
	before, err := c.readRustFSV2Replay(ctx, copyRun, rustFSBackupReceipt{}, storage.Disks)
	if err != nil {
		return zero, "", err
	}
	after, err := c.readRustFSV2Replay(ctx, copyRun, before.Archive.Backup, storage.Disks)
	if err != nil || after != before || sourceCurrent(ctx, c.run, source) != nil {
		return zero, "", errRustFSReplayScope
	}
	digest, err := after.confirmation()
	return after, digest, err
}

func (c client) readRustFSV2Replay(ctx context.Context, copyRun string, expected rustFSBackupReceipt, disks []cnpgRecoveryDiskBinding) (rustFSReplayObservation, error) {
	var zero rustFSReplayObservation
	cm, err := c.get(ctx, "configmap", "longhorn-system", rustFSCopyJournalName, false)
	record, decodeErr := readRustFSCopyRecord(cm)
	if err != nil || decodeErr != nil || record.AttemptRun != copyRun || record.Phase != "serving-v2" || record.Restore.Requested {
		return zero, errRustFSReplayScope
	}
	prior, err := readFirstFinishedRustFSRun(ctx, c, copyRun, record.AttemptSource)
	if err != nil || prior.Conclusion != "success" {
		return zero, errRustFSReplayScope
	}
	release, err := c.get(ctx, "helmrelease", rustFSNamespace, rustFSRelease, false)
	if err != nil || !rustFSReleaseReady(release) || benchmarkIdentity(release) != record.Original.Release ||
		value(release, "spec", "suspend") == true || value(release, "metadata", "annotations", rustFSCopyOwner) != nil ||
		text(release, "metadata", "labels", "kustomize.toolkit.fluxcd.io/name") != "infrastructure" ||
		text(release, "metadata", "labels", "kustomize.toolkit.fluxcd.io/namespace") != "flux-system" {
		return zero, errRustFSReplayScope
	}
	deployment, err := c.get(ctx, "deployment", rustFSNamespace, rustFSWorkload, false)
	if err != nil || benchmarkIdentity(deployment) != record.Original.Deployment ||
		!rustFSDeploymentReadyFor(deployment, rustFSTarget) ||
		text(deployment, "spec", "strategy", "type") != "Recreate" {
		return zero, errRustFSReplayScope
	}
	pods, err := c.list(ctx, "pods", rustFSNamespace)
	pod, podErr := rustFSServingPodFor(pods, rustFSTarget)
	if err != nil || podErr != nil || !recoveredStorageInventory(pods, "v1", "Pod", rustFSNamespace) ||
		benchmarkIdentity(pod) == record.Original.Pod {
		return zero, errRustFSReplayScope
	}
	owners, _ := value(pod, "metadata", "ownerReferences").([]any)
	if len(owners) != 1 {
		return zero, errRustFSReplayScope
	}
	owner, _ := owners[0].(object)
	replicaSet, err := c.get(ctx, "replicaset", rustFSNamespace, text(owner, "name"), false)
	if err != nil || !cnpgOperatorOwner(pod, "ReplicaSet", replicaSet) || !cnpgOperatorOwner(replicaSet, "Deployment", deployment) {
		return zero, errRustFSReplayScope
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", rustFSNamespace, rustFSTarget, false)
	if err != nil || value(claim, "metadata", "labels", rustFSBackupExclude) != nil {
		return zero, errRustFSReplayScope
	}
	size, bytes, err := rustFSReplayClaimCapacity(claim, record.Stage)
	if err != nil {
		return zero, errRustFSReplayScope
	}
	pv, vol, err := readQualifiedV2Attachment(ctx, c, claim, text(pod, "spec", "nodeName"), rustFSNamespace,
		size, bytes, disks, errRustFSReplayScope)
	if err != nil || pv != record.Stage.PV || vol != record.Stage.Volume ||
		c.verifyRustFSOriginalDetached(ctx, record.Stage) != nil || c.verifyRustFSClientRoutes(ctx, pod, true) != nil {
		return zero, errRustFSReplayScope
	}
	podID := benchmarkIdentity(pod)
	archive, err := c.rustFSReadReplayScope(ctx, podID, record.Stage.Claim, expected, size, time.Now())
	if err != nil || text(pod, "metadata", "labels", "app") != rustFSWorkload ||
		text(pod, "metadata", "labels", "pod-template-hash") != archive.TemplateHash {
		return zero, errRustFSReplayScope
	}
	witness, err := c.rustFSObjectWitness(ctx, podID)
	if err != nil {
		return zero, err
	}
	return rustFSReplayObservation{CopyJournal: benchmarkIdentity(cm), Claim: record.Stage.Claim, Pod: podID,
		Archive: archive, ObjectWitness: witness}, nil
}
