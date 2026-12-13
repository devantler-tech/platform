package main

import (
	"context"
	"errors"
	"time"
)

func (j *corootPrometheusReplayJournalState) installCorootPrometheusReplay(ctx context.Context, c client, plan corootPrometheusReplayPlan) error {
	if j.Attempt.Observation != plan.Source || j.Attempt.HelperDigest != plan.Runtime.Digest || j.Attempt.Executor != plan.Executor {
		return errCorootPrometheusOffsiteArchive
	}
	for _, role := range []string{"policy", "binding", "namespace", "network"} {
		if err := j.createCorootPrometheusReplayAsset(ctx, c, role); err != nil {
			return err
		}
	}
	receipt := benchmarkFenceReceipt{PolicyUID: j.Attempt.asset("policy").UID, BindingUID: j.Attempt.asset("binding").UID}
	if err := proveCorootPrometheusReplayAdmission(ctx, c, j.Attempt.Run, j.Attempt.Source, plan, receipt); err != nil {
		return err
	}
	size := text(plan.Assets.claim, "spec", "resources", "requests", "storage")
	activation := temporaryV2Activation{c: c, source: j.Attempt.Source, owner: j.Attempt.Run, pools: c.inventoryPools}
	storage, err := activation.recoveryClaimStorage(ctx, size)
	if err != nil || !recoveryJSONEqual(storage, plan.Storage) {
		return errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	for _, role := range []string{"claim", "modifiers"} {
		if err := j.createCorootPrometheusReplayAsset(ctx, c, role); err != nil {
			return err
		}
	}
	return nil
}

func (j *corootPrometheusReplayJournalState) createCorootPrometheusReplayAsset(ctx context.Context, c client, role string) error {
	expected, err := j.Attempt.expectedAssets()
	position := len(j.Attempt.Assets)
	if err != nil || position >= len(expected) || expected[position].role != role {
		return errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	asset := expected[position]
	name, namespace := text(asset.desired, "metadata", "name"), text(asset.desired, "metadata", "namespace")
	before, err := c.get(ctx, asset.resource, namespace, name, true)
	if err != nil || before != nil {
		return errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	if err := j.advance(ctx, c, role, benchmarkResource{}); err != nil {
		return err
	}
	created, err := c.create(ctx, j.Attempt.Source, asset.desired)
	if err != nil {
		return err
	}
	id := benchmarkIdentity(created)
	current, err := c.get(ctx, asset.resource, namespace, name, false)
	if err != nil || !corootPrometheusReplayAssetMatches(current, asset.desired, id, j.Attempt.Run) {
		return errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	return j.advance(ctx, c, role, id)
}

func corootPrometheusReplayAssetMatches(current, desired object, id benchmarkResource, run string) bool {
	if text(desired, "kind") == "Restore" {
		return corootPrometheusOffsiteRestoreMatches(current, desired, id, run)
	}
	return openBaoAuditReplayAssetMatches(current, desired, id)
}

func (j *corootPrometheusReplayJournalState) restoreCorootPrometheusArchive(ctx context.Context, c client, plan corootPrometheusReplayPlan) (corootPrometheusOffsiteData, error) {
	var zero corootPrometheusOffsiteData
	run, source := j.Attempt.Run, j.Attempt.Source
	witness, confirmation, err := c.observeCorootPrometheusReplay(ctx, source)
	if err != nil || witness != plan.Source || confirmation != j.Attempt.Confirmation {
		return zero, errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	runtime, err := captureNativeRestoreVelero(ctx, c, source)
	if err != nil || runtime != plan.Runtime {
		return zero, errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	activation := temporaryV2Activation{c: c, source: source, owner: run, pools: c.inventoryPools}
	storage, err := activation.observeRecoveryStorage(ctx, nil)
	if err != nil || !recoveryJSONEqual(storage, plan.Storage) {
		return zero, errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	receipt := benchmarkFenceReceipt{PolicyUID: j.Attempt.asset("policy").UID, BindingUID: j.Attempt.asset("binding").UID}
	if err := proveCorootPrometheusReplayAdmission(ctx, c, run, source, plan, receipt); err != nil {
		return zero, err
	}
	if err := j.verifyCorootPrometheusReplayControls(ctx, c, plan); err != nil {
		return zero, err
	}
	if err := j.createCorootPrometheusReplayAsset(ctx, c, "restore"); err != nil {
		return zero, err
	}
	restore, claim := j.Attempt.asset("restore"), j.Attempt.asset("claim")
	helper := "docker.io/velero/velero@sha256:" + plan.Runtime.Digest
	var replayed corootPrometheusOffsiteData
	err = waitReadyWithin(ctx, 75*time.Minute, func(ctx context.Context) error {
		record, err := c.get(ctx, "restores.velero.io", "velero", restore.Name, false)
		if err != nil || !corootPrometheusOffsiteRestoreMatches(record, plan.Assets.restore, restore, run) {
			return errors.Join(errReadinessTerminal, err, errCorootPrometheusOffsiteArchive)
		}
		phase := text(record, "status", "phase")
		if oldOpenBaoAuditRestoreFinished(phase) && cleanVeleroResult(record) != nil {
			return errors.Join(errReadinessTerminal, errCorootPrometheusOffsiteArchive)
		}
		if phase != "Completed" {
			return errCorootPrometheusOffsiteArchive
		}
		pod, err := c.get(ctx, "pod", restore.Name, witness.Archive.Pod.Name, false)
		if err != nil || text(pod, "status", "phase") == "Failed" || text(pod, "status", "phase") == "Succeeded" {
			return errors.Join(errReadinessTerminal, err, errCorootPrometheusOffsiteArchive)
		}
		replayed, err = c.verifyCorootPrometheusReplayHistory(ctx, run, helper, witness.Archive, restore,
			benchmarkIdentity(pod), claim, storage.Disks)
		return err
	})
	if err != nil {
		return zero, err
	}
	live, err := readCorootPrometheusSource(ctx, c)
	if err != nil || live != witness.Original {
		return zero, errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	if err := j.verifyCorootPrometheusReplayControls(ctx, c, plan); err != nil {
		return zero, err
	}
	return replayed, nil
}

func (j corootPrometheusReplayJournalState) verifyCorootPrometheusReplayControls(ctx context.Context, c client,
	plan corootPrometheusReplayPlan,
) error {
	for _, control := range []struct {
		role, resource string
		manifest       object
	}{
		{"namespace", "namespace", plan.Assets.namespace},
		{"network", "ciliumnetworkpolicy.cilium.io", plan.Assets.network},
		{"modifiers", "configmap", plan.Assets.modifiers},
	} {
		id := j.Attempt.asset(control.role)
		current, err := c.get(ctx, control.resource, id.Namespace, id.Name, false)
		if err != nil || !corootPrometheusReplayAssetMatches(current, control.manifest, id, j.Attempt.Run) {
			return errors.Join(err, errCorootPrometheusOffsiteArchive)
		}
	}
	return nil
}
