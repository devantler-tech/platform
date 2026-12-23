package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
)

const (
	rustFSCopyOperation    = "migrate-rustfs-v2"
	rustFSResumeOperation  = "resume-rustfs-v2"
	rustFSRestoreOperation = "restore-rustfs-original"
)

type rustFSCopyInput struct {
	StageRun, PriorAttempt string
}

type rustFSCopyPreflight struct {
	StageID       benchmarkResource
	Service       benchmarkResource
	Stage         rustFSStageRecord
	Original      rustFSSource
	ObjectWitness string
	Backup        rustFSBackupReceipt
}

func authorizeRustFSCopy(getenv func(string) string) (rustFSCopyInput, error) {
	raw := getenv("LONGHORN_V2_CONFIRM")
	op := getenv("LONGHORN_V2_OPERATION")
	if (op != rustFSCopyOperation && op != rustFSResumeOperation && op != rustFSRestoreOperation) ||
		getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" {
		return rustFSCopyInput{}, errRustFSCopy
	}
	fields, ok := strings.CutPrefix(raw, op+":")
	stage, prior, resumed := strings.Cut(fields, ":")
	current := getenv("GITHUB_RUN_ID")
	if !ok || !validCanonicalRunID(stage) || stage == current || resumed != (op != rustFSCopyOperation) ||
		resumed && (!validCanonicalRunID(prior) || prior == current || prior == stage) {
		return rustFSCopyInput{}, errRustFSCopy
	}
	return rustFSCopyInput{StageRun: stage, PriorAttempt: prior}, authorizeWorkflow(getenv, raw)
}

func (c client) readRustFSCopyPreflight(ctx context.Context, completedStage, run, source string) (rustFSCopyPreflight, error) {
	var zero rustFSCopyPreflight
	if c.context != "admin@prod" || !validBenchmarkOwner(run, source) || run == completedStage ||
		sourceCurrent(ctx, c.run, source) != nil {
		return zero, errRustFSCopy
	}
	cm, err := c.get(ctx, "configmap", "longhorn-system", rustFSStageRecordName, false)
	if err != nil {
		return zero, err
	}
	stage, err := readRustFSStageRecord(cm)
	if err != nil || stage.AttemptRun != completedStage || !stage.Detached {
		return zero, errors.Join(err, errRustFSCopy)
	}
	previous, err := readFirstFinishedRustFSRun(ctx, c, completedStage, stage.workflowSource())
	if err != nil || previous.Conclusion != "success" {
		return zero, errors.Join(err, errRustFSCopy)
	}
	original, _, err := observeRustFS(ctx, c, source)
	if err != nil || original.Claim != stage.Original || original.PV != stage.OriginalPV ||
		original.Volume != stage.OriginalVolume {
		return zero, errors.Join(err, errRustFSCopy)
	}
	service, err := c.get(ctx, "service", rustFSNamespace, rustFSWorkload, false)
	if err != nil {
		return zero, err
	}
	paused, err := rustFSServiceFenceState(service, benchmarkResource{}, "", "")
	if err != nil || paused {
		return zero, errors.Join(err, errRustFSCopy)
	}
	pod, err := c.get(ctx, "pod", rustFSNamespace, original.Pod.Name, false)
	if err != nil || !rustFSOwnsOriginalPod(pod, original) {
		return zero, errors.Join(err, errRustFSCopy)
	}
	if err := c.verifyRustFSClientRoutes(ctx, pod, true); err != nil {
		return zero, err
	}
	activation := temporaryV2Activation{c: c, source: source, owner: run, pools: c.inventoryPools}
	storage, err := activation.observeRecoveryStorage(ctx, nil)
	if err != nil || len(storage.Targets) != len(temporaryV2Selections) ||
		!slices.ContainsFunc(storage.Disks, func(d cnpgRecoveryDiskBinding) bool { return d.Node == stage.Node }) {
		return zero, errors.Join(err, errRustFSCopy)
	}
	if inventoryTemporaryNode.MatchString(original.Node) &&
		!slices.ContainsFunc(storage.Disks, func(d cnpgRecoveryDiskBinding) bool { return d.Node == original.Node }) {
		return zero, errRustFSCopy
	}
	if err := verifyKeeperCopyHostname(ctx, c, original.Node); err != nil {
		return zero, err
	}
	if err := c.verifyV2StageConsumers(ctx, rustFSNamespace, rustFSClaim, original.Pod, errRustFSCopy); err != nil {
		return zero, err
	}
	if err := c.verifyRustFSStageDetached(ctx, stage); err != nil {
		return zero, err
	}
	backup, err := c.rustFSSelectBackup(ctx, original.Claim, rustFSBackupReceipt{}, time.Now())
	if err != nil {
		return zero, err
	}
	witness, err := c.rustFSObjectWitness(ctx, original.Pod)
	if err != nil {
		return zero, err
	}
	latest, err := c.get(ctx, "configmap", "longhorn-system", rustFSStageRecordName, false)
	currentStage, decodeErr := readRustFSStageRecord(latest)
	if err != nil || decodeErr != nil || benchmarkIdentity(latest) != benchmarkIdentity(cm) || currentStage != stage {
		return zero, errors.Join(err, errRustFSCopy)
	}
	after, err := readRustFSSource(ctx, c)
	if err != nil || after != original || sourceCurrent(ctx, c.run, source) != nil {
		return zero, errors.Join(err, errRustFSCopy)
	}
	return rustFSCopyPreflight{StageID: benchmarkIdentity(cm), Service: benchmarkIdentity(service), Stage: stage, Original: original, ObjectWitness: witness, Backup: backup}, nil
}

func rustFSCopySourceWorker(name string) bool {
	return inventoryTarget.MatchString(name) || inventoryTemporaryNode.MatchString(name)
}
