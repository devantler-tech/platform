package main

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/devantler-tech/platform/internal/namespaceinventory"
)

func (j *actualBudgetOffsiteJournal) finishActualBudgetOffsiteReplay(ctx context.Context, c client, plan actualBudgetOffsiteReplayPlan,
	proof actualBudgetOffsiteData,
) (string, error) {
	run, source := j.Attempt.Run, j.Attempt.Source
	if proof.Target.Claim != j.Attempt.asset("claim") || proof.Target.Restore != j.Attempt.asset("restore") ||
		plan.Source != j.Attempt.Observation || j.Attempt.Pending != "" || j.Attempt.Proof != nil {
		return "", errActualBudgetOffsiteSource
	}
	helper := "docker.io/velero/velero@sha256:" + plan.Runtime.Digest
	data, err := c.verifyActualBudgetOffsitePayload(ctx, run, helper, plan.Source, plan.Assets, proof.Target, plan.Storage.Disks)
	if err != nil || data != proof {
		return "", errors.Join(err, errActualBudgetOffsiteSource)
	}
	next := j.Attempt
	next.Proof = &proof
	if err := j.record(ctx, c, next); err != nil {
		return "", err
	}
	if err := j.retireActualBudgetOffsiteStorage(ctx, c, plan, helper, proof); err != nil {
		return "", err
	}
	if err := j.removeActualBudgetOffsiteControls(ctx, c, plan, proof); err != nil {
		return "", err
	}
	_, current, err := c.readActualBudgetOffsiteStorage(ctx)
	if err != nil || current.Claim != plan.Source.Claim || current.PV != plan.Source.PV || current.Volume != plan.Source.Volume ||
		c.verifyActualBudgetOffsiteReplayScopeClear(ctx) != nil {
		return "", errors.Join(err, errActualBudgetOffsiteSource)
	}
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return "", err
	}
	next = j.Attempt
	next.Retired = true
	if err := j.record(ctx, c, next); err != nil {
		return "", err
	}
	return keeperTemplateSHA(j.Attempt)
}

func (j actualBudgetOffsiteJournal) retireActualBudgetOffsiteStorage(ctx context.Context, c client, plan actualBudgetOffsiteReplayPlan,
	helper string, proof actualBudgetOffsiteData,
) error {
	podID := proof.Target.Pod
	pod, err := c.get(ctx, "pod", podID.Namespace, podID.Name, false)
	_, digest, _ := strings.Cut(actualBudgetProofImage, "@")
	if err != nil || benchmarkIdentity(pod) != podID ||
		filesystemReplayProcess(pod, helper, "verify", "docker.io/actualbudget/actual-server@"+digest) != proof.Process {
		return errors.Join(err, errActualBudgetOffsiteSource)
	}
	source := j.Attempt.Source
	if err := c.deleteObserved(ctx, source, "/api/v1/namespaces/"+podID.Namespace+"/pods/"+podID.Name, pod); err != nil {
		return err
	}
	storage := filesystemReplayStorage{
		Restore: proof.Target.Restore, Pod: podID, Claim: proof.Target.Claim, PV: proof.PV, Volume: proof.Volume,
	}
	match := func(claim object) bool {
		return filesystemReplayBoundScratch(claim, plan.Assets.claim, proof.Target.Claim, proof.PV.Name, actualBudgetReplayClaim, actualBudgetReplayOwner)
	}
	read := func(ctx context.Context, policy string) (object, object, error) {
		return readFilesystemReplayDetachedScratch(ctx, c, storage, actualBudgetReplayClaim, proof.Target.Claim.Namespace,
			policy, match, errActualBudgetOffsiteSource)
	}
	if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		_, _, err := read(ctx, "Retain")
		return err
	}); err != nil {
		return err
	}
	return reclaimFilesystemReplayScratch(ctx, c, source, "Retain", storage, read, errActualBudgetOffsiteSource)
}

func (j actualBudgetOffsiteJournal) removeActualBudgetOffsiteControls(ctx context.Context, c client, plan actualBudgetOffsiteReplayPlan,
	proof actualBudgetOffsiteData,
) error {
	source, run := j.Attempt.Source, j.Attempt.Run
	restoreID := proof.Target.Restore
	restore, err := c.get(ctx, "restores.velero.io", "velero", restoreID.Name, false)
	if err != nil || !filesystemReplayRestoreMatches(restore, plan.Assets.restore, restoreID, actualBudgetReplayOwner, run) ||
		cleanVeleroResult(restore) != nil {
		return errors.Join(err, errActualBudgetOffsiteSource)
	}
	if err := c.deleteObserved(ctx, source, "/apis/velero.io/v1/namespaces/velero/restores/"+restoreID.Name, restore); err != nil {
		return err
	}
	if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		current, err := c.get(ctx, "restores.velero.io", "velero", restoreID.Name, true)
		if err != nil || current != nil {
			return errors.Join(err, errActualBudgetOffsiteSource)
		}
		transfer, err := c.get(ctx, "podvolumebackups.velero.io", "velero", plan.Source.Backup.Transfer.Name, true)
		if err != nil {
			return err
		}
		if benchmarkIdentity(transfer) != plan.Source.Backup.Transfer || cleanVeleroResult(transfer) != nil {
			return errors.Join(errReadinessTerminal, errActualBudgetOffsiteSource)
		}
		restoreTransfer, err := c.get(ctx, "podvolumerestores.velero.io", "velero", proof.Transfer.Name, true)
		if err != nil || restoreTransfer != nil {
			return errors.Join(err, errActualBudgetOffsiteSource)
		}
		return nil
	}); err != nil {
		return err
	}
	modifierID := j.Attempt.asset("modifiers")
	modifier, err := c.get(ctx, "configmap", modifierID.Namespace, modifierID.Name, false)
	if err != nil || !actualBudgetOffsiteAssetMatches(modifier, plan.Assets.modifiers, modifierID, run) {
		return errors.Join(err, errActualBudgetOffsiteSource)
	}
	if err := c.deleteObserved(ctx, source, "/api/v1/namespaces/velero/configmaps/"+modifierID.Name, modifier); err != nil {
		return err
	}
	ns := j.Attempt.asset("namespace")
	direct, err := readEmptyFilesystemReplayNamespace(ctx, c, run, "", ns, j.Attempt.asset("network"), plan.Assets.namespace,
		namespaceinventory.ObserveActualBudgetOffsiteReplay, errActualBudgetOffsiteSource)
	if err != nil {
		return err
	}
	if err := c.deleteObserved(ctx, source, "/api/v1/namespaces/"+ns.Name, direct); err != nil {
		return err
	}
	if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		current, err := c.get(ctx, "namespace", "", ns.Name, true)
		if err != nil || current != nil {
			return errors.Join(err, errActualBudgetOffsiteSource)
		}
		return nil
	}); err != nil {
		return err
	}
	return removeReplayAdmission(ctx, c, plan.Policy, source, j.Attempt.asset("policy"), j.Attempt.asset("binding"), false)
}
