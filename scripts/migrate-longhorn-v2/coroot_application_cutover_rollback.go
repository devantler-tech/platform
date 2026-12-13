package main

import (
	"context"
	"errors"
	"slices"
	"time"
)

func (j *corootApplicationCutoverJournal) restoreOriginal(ctx context.Context, disks []cnpgRecoveryDiskBinding) error {
	r := j.record
	if j.client.context != "admin@prod" || !r.valid() {
		return errCorootApplicationCutover
	}
	podFence, claimFence, err := corootApplicationCutoverFences(r.Stage, r.Run, r.Source, r.Executor)
	if err != nil {
		return err
	}
	if r.Rollback == "" {
		next := r
		next.Rollback = "requested"
		if !r.canRollback(next) {
			return errCorootApplicationCutover
		}
		if _, err := j.readRollbackOriginalClaim(ctx); err != nil {
			return err
		}
		if err := j.verifyServingPeer(ctx, disks); err != nil {
			return err
		}
		if err := j.settleRollbackShutdown(ctx, disks); err != nil {
			return err
		}
		r = j.record
		r.Rollback = "requested"
		if err := j.advanceRollback(ctx, r); err != nil {
			return err
		}
	}
	if r.Rollback == "requested" {
		if _, err := j.readRollbackOriginalClaim(ctx); err != nil {
			return err
		}
		if err := j.verifyServingPeer(ctx, disks); err != nil {
			if _, err := j.verifyOriginalReplacement(ctx, disks); err != nil {
				return err
			}
		}
		if err := j.removeCopyPod(ctx); err != nil {
			return err
		}
		stage := corootApplicationStage{c: j.client, record: r.Stage}
		if err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
			if _, err := j.readServingPeerStorage(ctx, disks); err != nil {
				return errors.Join(errReadinessTerminal, err)
			}
			return stage.verifyNoCSIAttachments(ctx, r.Stage.PV.Name, r.Stage.Volume.Name)
		}); err != nil {
			return err
		}
		if err := j.removeCopyControls(ctx); err != nil {
			return err
		}
		if err := j.releaseOriginalRollbackFinalizer(ctx); err != nil {
			return err
		}
		if _, err := j.readRollbackOriginalClaim(ctx); err != nil {
			return err
		}
		if err := j.releaseRollbackFence(ctx, podFence, r.PodFence); err != nil {
			return err
		}
		r.Rollback = "pod-fence-released"
		if err := j.advanceRollback(ctx, r); err != nil {
			return err
		}
	}
	if r.Rollback != "pod-fence-released" {
		return errCorootApplicationCutover
	}
	if err := waitReadyWithin(ctx, 10*time.Minute, func(ctx context.Context) error {
		var err error
		r.Restored, err = j.verifyOriginalReplacement(ctx, disks)
		return err
	}); err != nil {
		return err
	}
	if err := j.releaseRollbackFence(ctx, claimFence, r.ClaimFence); err != nil {
		return err
	}
	if restored, err := j.verifyOriginalReplacement(ctx, disks); err != nil || restored != r.Restored {
		return errors.Join(err, errCorootApplicationCutover)
	}
	r.Rollback = "original-serving"
	return j.advanceRollback(ctx, r)
}

func (j *corootApplicationCutoverJournal) settleRollbackShutdown(ctx context.Context, disks []cnpgRecoveryDiskBinding) error {
	r := j.record
	if r.Phase != "eviction-requested" && r.Phase != "original-stopped" {
		return nil
	}
	member := r.Stage.Before.Members[r.Stage.Ordinal]
	pod, err := j.client.get(ctx, "pod", member.Pod.Namespace, member.Pod.Name, true)
	if err != nil || pod == nil || value(pod, "metadata", "deletionTimestamp") == nil {
		return err
	}
	if err := j.proveFences(ctx); err != nil {
		return err
	}
	return j.stopOriginal(ctx, func(context.Context) error { return errCorootApplicationShutdown },
		func(ctx context.Context) error { return j.verifyServingPeer(ctx, disks) })
}

func (j corootApplicationCutoverJournal) releaseOriginalRollbackFinalizer(ctx context.Context) error {
	r := j.record
	member := r.Stage.Before.Members[r.Stage.Ordinal]
	pod, err := j.client.get(ctx, "pod", member.Pod.Namespace, member.Pod.Name, true)
	if err != nil || pod == nil {
		return err
	}
	finalizers, _ := value(pod, "metadata", "finalizers").([]any)
	if !slices.Contains(finalizers, any(corootApplicationShutdownFinalizer)) {
		return nil
	}
	if !corootApplicationShutdownProtected(pod) {
		return errCorootApplicationShutdown
	}
	process, running := corootApplicationProcess(pod, member)
	if value(pod, "metadata", "deletionTimestamp") != nil || !running || process != r.Process {
		return errCorootApplicationShutdown
	}
	if err := sourceCurrent(ctx, j.client.run, r.AttemptSource); err != nil {
		return err
	}
	return j.client.patch(ctx, "pod", member.Pod.Namespace, pod,
		object{"op": "test", "path": "/metadata/finalizers", "value": []any{corootApplicationShutdownFinalizer}},
		object{"op": "remove", "path": "/metadata/finalizers"})
}

func (j corootApplicationCutoverJournal) readRollbackOriginalClaim(ctx context.Context) (object, error) {
	target := j.record.claimReleaseTargets()[0]
	claim, claimErr := j.client.get(ctx, "persistentvolumeclaim", target.claim.Namespace, target.claim.Name, false)
	pv, pvErr := j.client.get(ctx, "persistentvolume", "", target.pv.Name, false)
	if claimErr != nil || pvErr != nil || claim == nil || !target.matches(claim, pv) {
		return nil, errors.Join(claimErr, pvErr, errCorootApplicationCutover)
	}
	return claim, nil
}

func (j corootApplicationCutoverJournal) releaseRollbackFence(ctx context.Context, policy object, receipt benchmarkFenceReceipt) error {
	if receipt.PolicyUID != "" {
		return removeOwnedStorageFence(ctx, j.client, j.record.AttemptSource, policy, receipt, corootApplicationCopyOwner)
	}
	name := text(policy, "metadata", "name")
	observedPolicy, policyErr := j.client.get(ctx, keeperPolicyKind, "", name, true)
	observedBinding, bindingErr := j.client.get(ctx, keeperBindingKind, "", name, true)
	if policyErr != nil || bindingErr != nil || observedPolicy != nil || observedBinding != nil {
		return errors.Join(policyErr, bindingErr, errCorootApplicationCutover)
	}
	return nil
}

func (j corootApplicationCutoverJournal) verifyOriginalReplacement(ctx context.Context, disks []cnpgRecoveryDiskBinding) (benchmarkResource, error) {
	var zero benchmarkResource
	r := j.record
	controller, err := j.readServingPeerStorage(ctx, disks)
	if err != nil || !corootApplicationCutoverControllerMatches(controller, r, 2) {
		return zero, errors.Join(err, errCorootApplicationCutover)
	}
	if _, err := j.readRollbackOriginalClaim(ctx); err != nil {
		return zero, err
	}
	original := r.Stage.Before.Members[r.Stage.Ordinal].Source
	observed, err := readCorootApplicationMember(ctx, j.client, r.Stage.Before, r.Stage.Ordinal)
	if err != nil || observed.Source.ClaimUID != original.ClaimUID || observed.Source.PVUID != original.PVUID || observed.Source.Handle != original.Handle ||
		!verifyCorootApplicationEndpoints(ctx, j.client, r.Stage.Before.Service, observed.Pod, r.Peer) {
		return zero, errors.Join(err, errCorootApplicationCutover)
	}
	budget, err := j.client.get(ctx, "poddisruptionbudget", corootApplicationNamespace, corootApplication, false)
	if err != nil || benchmarkIdentity(budget) != r.Stage.Before.Budget || !corootApplicationBudgetMatches(budget, controller, 2) {
		return zero, errors.Join(err, errCorootApplicationCutover)
	}
	return observed.Pod, nil
}
