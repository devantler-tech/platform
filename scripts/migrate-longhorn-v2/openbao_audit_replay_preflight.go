package main

import (
	"context"
	"errors"
	"time"
)

type openBaoAuditReplayPlan struct {
	Source          openBaoAuditReplaySource
	Runtime         nativeRestoreVeleroEpoch
	Storage         cnpgStorageEnvironment
	Executor        string
	Assets          openBaoAuditRecoveryAssets
	Policy, Binding object
	OriginalClaim   object
}

func prepareOpenBaoAuditReplay(ctx context.Context, c client, run, source string, req openBaoAuditReplayRequest, now time.Time) (openBaoAuditReplayPlan, error) {
	var zero openBaoAuditReplayPlan
	if c.context != "admin@prod" || !validBenchmarkOwner(run, source) || run == req.BackupRun ||
		!knownOpenBaoMember(req.Member) || !validCanonicalRunID(req.BackupRun) || !retentionDigest.MatchString(req.Confirmation) ||
		sourceCurrent(ctx, c.run, source) != nil {
		return zero, errOpenBaoAuditArchive
	}
	witness, err := c.readOpenBaoAuditReplaySource(ctx, req.Member, req.BackupRun, now)
	if err != nil {
		return zero, err
	}
	digest, err := witness.confirmation()
	if err != nil || digest != req.Confirmation {
		return zero, errOpenBaoAuditArchive
	}
	velero, err := captureNativeRestoreVelero(ctx, c, source)
	if err != nil {
		return zero, err
	}
	helper := "docker.io/velero/velero@sha256:" + velero.Digest
	assets, err := openBaoAuditRestoreAssets(run, witness.Snapshot, helper)
	if err != nil {
		return zero, err
	}
	originalClaim, err := openBaoAuditOriginalClaimAsset(run, witness.Original)
	if err != nil {
		return zero, err
	}
	executor, err := corootKeeperFenceUser(ctx, c)
	if err != nil {
		return zero, errors.New("the audit replay executor identity is unverified")
	}
	policy, binding, err := openBaoAuditRestoreFence(run, witness.Snapshot, helper, executor)
	if err != nil {
		return zero, err
	}
	if err := verifyActualBudgetRestoreClass(ctx, c); err != nil {
		return zero, errors.New("the audit replay storage class is unverified")
	}
	if err := c.verifyOpenBaoAuditReplayScopeClear(ctx); err != nil {
		return zero, err
	}
	size := text(assets.claim, "spec", "resources", "requests", "storage")
	activation := temporaryV2Activation{c: c, source: source, owner: run, pools: c.inventoryPools}
	storage, err := activation.recoveryClaimStorage(ctx, size)
	if err != nil {
		return zero, err
	}
	return openBaoAuditReplayPlan{Source: witness, Runtime: velero, Storage: storage, Executor: executor, Assets: assets,
		Policy: policy, Binding: binding, OriginalClaim: originalClaim}, nil
}
