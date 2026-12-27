package main

import (
	"context"
	"errors"
	"fmt"
	"time"
)

func runActualBudgetOffsiteReplay(ctx context.Context, c client, run, source, release, confirmation string) (string, error) {
	if err := c.verifyStorageMigrationRelease(ctx, release); err != nil {
		return "", err
	}
	plan, err := prepareActualBudgetOffsiteReplay(ctx, c, run, source, confirmation)
	if err != nil {
		return "", fmt.Errorf("qualify the isolated Actual Budget replay: %w", err)
	}
	if err := c.verifyStorageMigrationRelease(ctx, release); err != nil {
		return "", err
	}
	journal, err := openActualBudgetOffsiteAttempt(ctx, c, run, source, confirmation, plan)
	if err != nil {
		return "", fmt.Errorf("record the isolated Actual Budget replay: %w", err)
	}
	if err := journal.installActualBudgetOffsiteReplay(ctx, c, plan); err != nil {
		return "", fmt.Errorf("isolate the Actual Budget replay: %w", err)
	}
	data, err := journal.restoreActualBudgetOffsiteReplay(ctx, c, plan)
	if err != nil {
		return "", fmt.Errorf("restore and read the Actual Budget archive: %w", err)
	}
	if err := c.verifyStorageMigrationRelease(ctx, release); err != nil {
		return "", err
	}
	receipt, err := journal.finishActualBudgetOffsiteReplay(ctx, c, plan, data)
	if err != nil {
		return "", err
	}
	if err := c.verifyStorageMigrationRelease(ctx, release); err != nil {
		return "", err
	}
	return receipt, nil
}

func (j *actualBudgetOffsiteJournal) installActualBudgetOffsiteReplay(ctx context.Context, c client, plan actualBudgetOffsiteReplayPlan) error {
	if j.Attempt.Observation != plan.Source || j.Attempt.Executor != plan.Executor || j.Attempt.HelperDigest != plan.Runtime.Digest {
		return errActualBudgetOffsiteSource
	}
	for _, role := range []string{"policy", "binding", "namespace", "network"} {
		if err := j.createAsset(ctx, c, role); err != nil {
			return err
		}
	}
	if err := j.requireActualBudgetOffsiteControls(ctx, c, plan); err != nil {
		return err
	}
	size := text(plan.Assets.claim, "spec", "resources", "requests", "storage")
	activation := temporaryV2Activation{c: c, source: j.Attempt.Source, owner: j.Attempt.Run, pools: c.inventoryPools}
	storage, err := activation.recoveryClaimStorage(ctx, size)
	if err != nil || !recoveryJSONEqual(storage, plan.Storage) {
		return errors.Join(err, errActualBudgetOffsiteSource)
	}
	for _, role := range []string{"claim", "modifiers"} {
		if err := j.createAsset(ctx, c, role); err != nil {
			return err
		}
	}
	return nil
}

func (j actualBudgetOffsiteJournal) requireActualBudgetOffsiteControls(ctx context.Context, c client, plan actualBudgetOffsiteReplayPlan) error {
	networkID := j.Attempt.asset("network")
	network, err := c.get(ctx, "ciliumnetworkpolicy.cilium.io", networkID.Namespace, networkID.Name, false)
	if err != nil || !actualBudgetOffsiteAssetMatches(network, plan.Assets.network, networkID, j.Attempt.Run) {
		return errors.Join(err, errActualBudgetOffsiteSource)
	}
	return proveActualBudgetOffsiteReplayAdmission(ctx, c, j.Attempt.Run, j.Attempt.Source, plan,
		benchmarkFenceReceipt{PolicyUID: j.Attempt.asset("policy").UID, BindingUID: j.Attempt.asset("binding").UID})
}

func (j *actualBudgetOffsiteJournal) restoreActualBudgetOffsiteReplay(ctx context.Context, c client, plan actualBudgetOffsiteReplayPlan) (actualBudgetOffsiteData, error) {
	var zero actualBudgetOffsiteData
	run, source := j.Attempt.Run, j.Attempt.Source
	current, digest, err := c.observeActualBudgetOffsiteReplay(ctx, source)
	if err != nil || current != plan.Source || digest != j.Attempt.Confirmation {
		return zero, errors.Join(err, errActualBudgetOffsiteSource)
	}
	runtime, err := captureNativeRestoreVelero(ctx, c, source)
	if err != nil || runtime != plan.Runtime {
		return zero, errors.Join(err, errActualBudgetOffsiteSource)
	}
	activation := temporaryV2Activation{c: c, source: source, owner: run, pools: c.inventoryPools}
	storage, err := activation.observeRecoveryStorage(ctx, nil)
	if err != nil || !recoveryJSONEqual(storage, plan.Storage) {
		return zero, errors.Join(err, errActualBudgetOffsiteSource)
	}
	if err := j.requireActualBudgetOffsiteControls(ctx, c, plan); err != nil {
		return zero, err
	}
	for _, pending := range []struct {
		resource, role string
		desired        object
	}{{"persistentvolumeclaim", "claim", plan.Assets.claim}, {"configmap", "modifiers", plan.Assets.modifiers}} {
		id := j.Attempt.asset(pending.role)
		current, err := c.get(ctx, pending.resource, id.Namespace, id.Name, false)
		if err != nil || !actualBudgetOffsiteAssetMatches(current, pending.desired, id, run) {
			return zero, errors.Join(err, errActualBudgetOffsiteSource)
		}
		if pending.role == "claim" && !prometheusPendingScratch(current, pending.desired, id) {
			return zero, errActualBudgetOffsiteSource
		}
	}
	if err := j.createAsset(ctx, c, "restore"); err != nil {
		return zero, err
	}
	target := actualBudgetOffsiteRecoveryTarget{Restore: j.Attempt.asset("restore"), Claim: j.Attempt.asset("claim")}
	helper := "docker.io/velero/velero@sha256:" + plan.Runtime.Digest
	var replayed actualBudgetOffsiteData
	err = waitReadyWithin(ctx, 75*time.Minute, func(ctx context.Context) error {
		record, err := c.get(ctx, "restores.velero.io", "velero", target.Restore.Name, false)
		if err != nil {
			return err
		}
		if !filesystemReplayRestoreMatches(record, plan.Assets.restore, target.Restore, actualBudgetReplayOwner, run) {
			return errors.Join(errReadinessTerminal, errActualBudgetOffsiteSource)
		}
		phase := text(record, "status", "phase")
		if oldOpenBaoAuditRestoreFinished(phase) && cleanVeleroResult(record) != nil {
			return errors.Join(errReadinessTerminal, errActualBudgetOffsiteSource)
		}
		if phase != "Completed" {
			return errActualBudgetOffsiteSource
		}
		pod, err := c.get(ctx, "pod", target.Restore.Name, plan.Source.Archived.Pod.Name, true)
		if err != nil {
			return err
		}
		if text(pod, "status", "phase") == "Failed" || text(pod, "status", "phase") == "Succeeded" {
			return errors.Join(errReadinessTerminal, errActualBudgetOffsiteSource)
		}
		if !ready(valueObject(pod, "status")) {
			return errActualBudgetOffsiteSource
		}
		target.Pod = benchmarkIdentity(pod)
		replayed, err = c.verifyActualBudgetOffsitePayload(ctx, run, helper, plan.Source, plan.Assets, target, storage.Disks)
		return err
	})
	return replayed, err
}
