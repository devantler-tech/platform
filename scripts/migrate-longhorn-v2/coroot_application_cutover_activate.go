package main

import (
	"context"
	"errors"
	"strconv"
	"time"
)

func (j *corootApplicationCutoverJournal) activateReplacement(ctx context.Context, disks []cnpgRecoveryDiskBinding) error {
	r := j.record
	if j.client.context != "admin@prod" || !r.valid() {
		return errCorootApplicationCutover
	}
	podFence, claimFence, err := corootApplicationCutoverFences(r.Stage, r.Run, r.Source, r.Executor)
	if err != nil {
		return err
	}
	if r.Phase == "destination-bound" {
		if err := j.proveFences(ctx); err != nil {
			return err
		}
		if err := j.verifyServingPeer(ctx, disks); err != nil {
			return err
		}
		r.Phase = "activation-requested"
		if err := j.advance(ctx, r); err != nil {
			return err
		}
	}
	if r.Phase == "activation-requested" {
		if _, err := j.readBoundReplacement(ctx); err != nil {
			return err
		}
		if _, err := observeBenchmarkReferenceFence(ctx, j.client, claimFence, r.ClaimFence); err != nil {
			return err
		}
		if err := j.verifyActivationPeer(ctx, disks); err != nil {
			return err
		}
		if err := removeOwnedStorageFence(ctx, j.client, r.AttemptSource, podFence, r.PodFence, corootApplicationCopyOwner); err != nil {
			return err
		}
		r.Phase = "activation-released"
		if err := j.advance(ctx, r); err != nil {
			return err
		}
	}
	if r.Phase == "activation-released" {
		if err := waitReadyWithin(ctx, 10*time.Minute, func(ctx context.Context) error {
			serving, err := j.verifyReplacementStorage(ctx, disks)
			if err == nil {
				r.Serving = serving
			}
			return err
		}); err != nil {
			return err
		}
		r.Phase = "replacement-verified"
		if err := j.advance(ctx, r); err != nil {
			return err
		}
	}
	if r.Phase != "replacement-verified" {
		return errCorootApplicationCutover
	}
	if serving, err := j.verifyReplacementStorage(ctx, disks); err != nil || serving != r.Serving {
		return errors.Join(err, errCorootApplicationCutover)
	}
	if err := removeOwnedStorageFence(ctx, j.client, r.AttemptSource, claimFence, r.ClaimFence, corootApplicationCopyOwner); err != nil {
		return err
	}
	r.Phase = "serving-v2"
	return j.advance(ctx, r)
}

func (j corootApplicationCutoverJournal) verifyActivationPeer(ctx context.Context, disks []cnpgRecoveryDiskBinding) error {
	if err := j.verifyServingPeer(ctx, disks); err == nil {
		return nil
	}
	// A previous attempt may already have removed the Pod fence. Before
	// completing that phase, allow only the same proven V2 replacement.
	_, err := j.verifyReplacementStorage(ctx, disks)
	return err
}

func (j corootApplicationCutoverJournal) readBoundReplacement(ctx context.Context) (object, error) {
	r := j.record
	claim, err := j.client.get(ctx, "persistentvolumeclaim", r.Replacement.Namespace, r.Replacement.Name, false)
	if err != nil || benchmarkIdentity(claim) != r.Replacement || !r.rebind().matchesReplacementClaim(claim) ||
		text(claim, "status", "phase") != "Bound" || text(claim, "status", "capacity", "storage") != corootApplicationVolumeSize {
		return nil, errors.Join(err, errCorootApplicationRebind)
	}
	destination, err := j.client.get(ctx, "persistentvolume", "", r.Stage.PV.Name, false)
	if err != nil || text(destination, "status", "phase") != "Bound" ||
		!retainedPVBinding(destination, r.Stage.PV, r.Replacement, corootApplicationNamespace, "longhorn-v2", "driver.longhorn.io", r.Stage.Volume.Name) {
		return nil, errors.Join(err, errCorootApplicationRebind)
	}
	old := r.claimReleaseTargets()[0]
	original, err := j.client.get(ctx, "persistentvolume", "", old.pv.Name, false)
	if err != nil || !old.matches(nil, original) {
		return nil, errors.Join(err, errCorootApplicationRebind)
	}
	if err := j.verifyProviderDetached(ctx); err != nil {
		return nil, err
	}
	stage := corootApplicationStage{c: j.client, record: r.Stage}
	if err := stage.verifyNoCSIAttachments(ctx, old.pv.Name, old.handle); err != nil {
		return nil, err
	}
	return claim, nil
}

func (j corootApplicationCutoverJournal) verifyReplacementStorage(ctx context.Context, disks []cnpgRecoveryDiskBinding) (benchmarkResource, error) {
	var zero benchmarkResource
	r := j.record
	member := r.Stage.Before.Members[r.Stage.Ordinal]
	pod, err := j.client.get(ctx, "pod", member.Pod.Namespace, member.Pod.Name, false)
	if err != nil || !corootApplicationClaimMountedPod(pod, r.Stage.Before, member.Pod.Name, r.Replacement.Name) {
		return zero, errors.Join(err, errCorootApplicationCutover)
	}
	id, node := benchmarkIdentity(pod), text(pod, "spec", "nodeName")
	process, running := readCorootContainerProcess(pod, "coroot", corootApplicationImageID)
	started, startErr := time.Parse(time.RFC3339Nano, process.StartedAt)
	requested, requestErr := time.Parse(time.RFC3339Nano, r.StopRequestedAt)
	if !running || startErr != nil || requestErr != nil || !started.After(requested) ||
		process.Container == r.Process.Container || id.UID == member.Pod.UID ||
		value(pod, "spec", "terminationGracePeriodSeconds") != float64(corootApplicationShutdownGrace) {
		return zero, errCorootApplicationCutover
	}
	claim, err := j.readBoundReplacement(ctx)
	if err != nil {
		return zero, err
	}
	pv, volume, err := readQualifiedV2Attachment(ctx, j.client, claim, node, corootApplicationNamespace,
		corootApplicationVolumeSize, strconv.FormatUint(10*recoveryGiB, 10), disks, errCorootApplicationCutover)
	if err != nil || pv != r.Stage.PV || volume != r.Stage.Volume {
		return zero, errors.Join(err, errCorootApplicationCutover)
	}
	j.record.Phase, j.record.Serving = "replacement-verified", id
	if err := j.verifyServingPeer(ctx, disks); err != nil {
		return zero, err
	}
	controller, err := j.client.get(ctx, "statefulset", corootApplicationNamespace, corootApplication, false)
	if err != nil || !corootApplicationCutoverControllerMatches(controller, j.record, 2) {
		return zero, errors.Join(err, errCorootApplicationCutover)
	}
	budget, err := j.client.get(ctx, "poddisruptionbudget", corootApplicationNamespace, corootApplication, false)
	if err != nil || benchmarkIdentity(budget) != r.Stage.Before.Budget || !corootApplicationBudgetMatches(budget, controller, 2) {
		return zero, errors.Join(err, errCorootApplicationCutover)
	}
	return id, nil
}
