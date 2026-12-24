package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
)

func runFirstCorootClickHouseCutover(ctx context.Context, c client, run, source string, ordinal int,
	confirmation string, disks []cnpgRecoveryDiskBinding) (corootClickHouseCutoverRecord, error) {
	record, err := readCorootClickHouseCutoverPlan(ctx, c, run, source, ordinal, confirmation, disks...)
	if err != nil {
		return record, err
	}
	journal, err := beginCorootClickHouseCutover(ctx, c, record)
	if err != nil {
		return record, err
	}
	journal.disks = disks
	return journal.execute(ctx, disks)
}

func resumeCorootClickHouseCutover(ctx context.Context, c client, run string, input corootClickHouseCutoverInput,
	disks []cnpgRecoveryDiskBinding) (corootClickHouseCutoverRecord, error) {
	journal, err := bindInterruptedClickHouseCutover(ctx, c, run, input, false)
	if err != nil {
		return journal.record, err
	}
	journal.disks = disks
	if err := journal.refreshServingPeer(ctx); err != nil {
		return journal.record, fmt.Errorf("requalify the serving ClickHouse peer: %w", err)
	}
	return journal.execute(ctx, disks)
}

func bindInterruptedClickHouseCutover(ctx context.Context, c client, run string, input corootClickHouseCutoverInput,
	rollback bool) (corootClickHouseCutoverJournal, error) {
	var none corootClickHouseCutoverJournal
	source, prior, ordinal, confirmation := input.RuntimeSource, input.Prior, input.Ordinal, input.Confirmation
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
	const workflowPath = ".github/workflows/prepare-longhorn-v2-node.yaml"
	workflowSource := record.attemptWorkflowSource()
	previous, err := readFinishedMigrationRun(ctx, c, prior, workflowSource)
	if err != nil || previous.Path != workflowPath {
		return none, errors.Join(err, errCorootClickHouseCutover)
	}
	if previous.Attempt != 1 {
		previous, err = readFinishedMigrationRunAttempt(ctx, c, prior, workflowSource, true)
		if err != nil || previous.Path != workflowPath {
			return none, errors.Join(err, errCorootClickHouseCutover)
		}
	}
	switch previous.Conclusion {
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
	continued.AttemptDispatchSource = input.DispatchSource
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
		if err := j.verifyEvictableOriginal(ctx, disks); err != nil {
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
			return fmt.Errorf("prove the ClickHouse Pod and claim admission fences: %w", err)
		}
		next := j.record
		next.Phase = "fences-verified"
		return j.advance(ctx, next)
	case "fences-verified", "eviction-requested":
		return j.stopOriginal(ctx, disks)
	case "clean-shutdown":
		if err := j.stopOriginal(ctx, disks); err != nil {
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
