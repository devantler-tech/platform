package main

import (
	"context"
	"errors"
	"strconv"
)

func runFirstCorootClickHouseCutover(ctx context.Context, c client, run, source string, ordinal int,
	confirmation string, disks []cnpgRecoveryDiskBinding) (corootClickHouseCutoverRecord, error) {
	record, err := readCorootClickHouseCutoverPlan(ctx, c, run, source, ordinal, confirmation)
	if err != nil {
		return record, err
	}
	journal, err := beginCorootClickHouseCutover(ctx, c, record)
	if err != nil {
		return record, err
	}
	return journal.execute(ctx, disks)
}

func resumeCorootClickHouseCutover(ctx context.Context, c client, run, source, prior string, ordinal int,
	confirmation string, disks []cnpgRecoveryDiskBinding) (corootClickHouseCutoverRecord, error) {
	journal, err := bindInterruptedClickHouseCutover(ctx, c, run, source, prior, ordinal, confirmation, false)
	if err != nil {
		return journal.record, err
	}
	if err := journal.refreshServingPeer(ctx); err != nil {
		return journal.record, err
	}
	return journal.execute(ctx, disks)
}

func bindInterruptedClickHouseCutover(ctx context.Context, c client, run, source, prior string, ordinal int,
	confirmation string, rollback bool) (corootClickHouseCutoverJournal, error) {
	var none corootClickHouseCutoverJournal
	if c.context != "admin@prod" || !validBenchmarkOwner(run, source) || run == prior ||
		!benchmarkRunPattern.MatchString(prior) || ordinal < 0 || ordinal > 1 || !retentionDigest.MatchString(confirmation) {
		return none, errCorootClickHouseCutover
	}
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return none, err
	}
	name := "longhorn-v2-coroot-clickhouse-cutover-" + strconv.Itoa(ordinal)
	cm, err := c.get(ctx, "configmap", "longhorn-system", name, false)
	if err != nil {
		return none, err
	}
	record, err := readCorootClickHouseCutoverRecord(cm)
	if err != nil || record.AttemptRun != prior || record.Stage.Ordinal != ordinal || record.Phase == "complete" ||
		record.Stage.Confirmation != confirmation || record.Run == run {
		return none, errors.Join(err, errCorootClickHouseCutover)
	}
	if (rollback && (!record.canReopenOriginal() || record.Rollback == "source-ready")) || (!rollback && record.Rollback != "") {
		return none, errCorootClickHouseCutover
	}
	previous, err := previousMigrationRun(ctx, c, prior, record.AttemptSource)
	if err != nil || text(previous, "path") != ".github/workflows/prepare-longhorn-v2-node.yaml" {
		return none, errors.Join(err, errCorootClickHouseCutover)
	}
	switch text(previous, "conclusion") {
	case "failure", "cancelled", "timed_out":
	default:
		return none, errCorootClickHouseCutover
	}
	executor, err := corootKeeperFenceUser(ctx, c)
	if err != nil || executor != record.FenceUser {
		return none, errors.Join(err, errCorootClickHouseCutover)
	}
	journal := corootClickHouseCutoverJournal{client: c, identity: benchmarkIdentity(cm), record: record}
	continued := record
	continued.AttemptRun, continued.AttemptSource = run, source
	if err := journal.write(ctx, continued); err != nil {
		return journal, err
	}
	return journal, nil
}

func (j *corootClickHouseCutoverJournal) execute(ctx context.Context, disks []cnpgRecoveryDiskBinding) (corootClickHouseCutoverRecord, error) {
	for range corootClickHouseCutoverPhases {
		if j.record.Phase == "complete" {
			return j.record, nil
		}
		if err := j.nextCutoverStep(ctx, disks); err != nil {
			return j.record, err
		}
	}
	return j.record, errCorootClickHouseCutover
}

func (j *corootClickHouseCutoverJournal) nextCutoverStep(ctx context.Context, disks []cnpgRecoveryDiskBinding) error {
	var asset string
	switch j.record.Phase {
	case "planned":
		if err := j.verifyEvictableOriginal(ctx); err != nil {
			return err
		}
		asset = "pod-policy-created"
	case "pod-policy-created":
		asset = "pod-binding-created"
	case "pod-binding-created":
		asset = "claim-policy-created"
	case "claim-policy-created":
		asset = "claim-binding-created"
	case "claim-binding-created":
		if err := j.proveFences(ctx); err != nil {
			return err
		}
		next := j.record
		next.Phase = "fences-verified"
		return j.advance(ctx, next)
	case "fences-verified", "eviction-requested":
		return j.stopOriginal(ctx)
	case "clean-shutdown":
		if err := j.stopOriginal(ctx); err != nil {
			return err
		}
		asset = "copy-isolation-created"
	case "copy-isolation-created":
		asset = "copy-gate-created"
	case "copy-gate-created":
		asset = "copy-pod-created"
	case "copy-pod-created", "copy-permitted":
		return j.verifyAndRunCopy(ctx, disks)
	case "copy-verified":
		return j.retireVerifiedCopy(ctx)
	case "copied-volumes-detached", "claim-release-requested":
		return j.releaseCopiedClaims(ctx)
	case "claims-released", "replacement-create-requested", "replacement-created", "destination-rebind-requested":
		return j.bindCopiedClaim(ctx)
	case "destination-bound", "member-release-requested", "member-released", "replacement-verified":
		return j.activateReplacement(ctx, disks)
	default:
		return errCorootClickHouseCutover
	}
	_, err := j.createAsset(ctx, asset)
	return err
}
