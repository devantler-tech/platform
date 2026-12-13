package main

import (
	"context"
	"strings"
)

const (
	rustFSReplayObserveOperation = "observe-rustfs-v2-replay"
	rustFSReplayOperation        = "replay-rustfs-v2"
)

type rustFSReplayRequest struct {
	CutoverRun, Confirmation string
}

func authorizeRustFSReplay(getenv func(string) string, operation string) (rustFSReplayRequest, error) {
	var zero rustFSReplayRequest
	raw := getenv("LONGHORN_V2_CONFIRM")
	fields, exact := strings.CutPrefix(raw, operation+":")
	cutover, digest, withDigest := strings.Cut(fields, ":")
	if !exact || !validCanonicalRunID(cutover) || cutover == getenv("GITHUB_RUN_ID") ||
		operation != getenv("LONGHORN_V2_OPERATION") || getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" ||
		(operation != rustFSReplayObserveOperation && operation != rustFSReplayOperation) ||
		(operation == rustFSReplayObserveOperation && withDigest) ||
		(operation == rustFSReplayOperation && (!withDigest || !retentionDigest.MatchString(digest))) {
		return zero, errRustFSReplayScope
	}
	if err := authorizeWorkflow(getenv, raw); err != nil {
		return zero, err
	}
	return rustFSReplayRequest{CutoverRun: cutover, Confirmation: digest}, nil
}

type rustFSReplayPlan struct {
	Source          rustFSReplayObservation
	Runtime         nativeRestoreVeleroEpoch
	Storage         cnpgStorageEnvironment
	Executor        string
	Assets          rustFSReplayManifests
	Policy, Binding object
}

func (c client) prepareRustFSReplay(ctx context.Context, run, source, digest string, req rustFSReplayRequest) (rustFSReplayPlan, error) {
	var zero rustFSReplayPlan
	if !retentionDigest.MatchString(req.Confirmation) || c.verifyStorageMigrationRelease(ctx, digest) != nil {
		return zero, errRustFSReplayScope
	}
	if err := c.verifyReplayScopeClear(ctx, rustFSReplayNamespacePrefix, rustFSReplayOwner); err != nil {
		return zero, err
	}
	observation, confirmation, err := c.observeRustFSV2Replay(ctx, run, source, req.CutoverRun)
	if err != nil || confirmation != req.Confirmation {
		return zero, errRustFSReplayScope
	}
	runtime, err := captureNativeRestoreVelero(ctx, c, source)
	if err != nil {
		return zero, err
	}
	helper := "docker.io/velero/velero@sha256:" + runtime.Digest
	executor, err := corootKeeperFenceUser(ctx, c)
	if err != nil {
		return zero, err
	}
	assets, err := rustFSReplayAssets(run, observation.Archive, helper)
	if err != nil {
		return zero, err
	}
	policy, binding, err := rustFSReplayFence(run, observation.Archive, helper, executor)
	if err != nil {
		return zero, err
	}
	if err := verifyActualBudgetRestoreClass(ctx, c); err != nil {
		return zero, err
	}
	allocation := temporaryV2Activation{c: c, source: source, owner: run, pools: c.inventoryPools}
	storage, err := allocation.recoveryClaimStorage(ctx, text(assets.claim, "spec", "resources", "requests", "storage"))
	if err != nil {
		return zero, err
	}
	if sourceCurrent(ctx, c.run, source) != nil || c.verifyStorageMigrationRelease(ctx, digest) != nil {
		return zero, errRustFSReplayScope
	}
	return rustFSReplayPlan{Source: observation, Runtime: runtime, Storage: storage, Executor: executor,
		Assets: assets, Policy: policy, Binding: binding}, nil
}
