package main

import (
	"context"
	"errors"
	"reflect"
	"time"
)

func rollBackCorootClickHouseBeforeClaimRelease(ctx context.Context, c client, run, source, prior string, ordinal int,
	confirmation string) (corootClickHouseCutoverRecord, error) {
	j, err := bindInterruptedClickHouseCutover(ctx, c, run, source, prior, ordinal, confirmation, true)
	if err != nil {
		return j.record, err
	}
	if err := j.reopenOriginal(ctx); err != nil {
		return j.record, err
	}
	return j.record, nil
}

func (j *corootClickHouseCutoverJournal) reopenOriginal(ctx context.Context) error {
	if !j.record.canReopenOriginal() {
		return errCorootClickHouseCutover
	}
	if err := j.verifyOriginalClaimForRollback(ctx); err != nil {
		return err
	}
	if j.record.Rollback == "" {
		if err := j.reconcileCreationForRollback(ctx); err != nil {
			return err
		}
		next := j.record
		next.Rollback = "requested"
		if err := j.write(ctx, next); err != nil {
			return err
		}
	}
	r := j.record
	assets, err := r.copyAssets()
	if err != nil {
		return err
	}
	if err := j.retireCopyPod(ctx, assets.Pod); err != nil {
		return err
	}
	if err := j.retireRollbackCopyControls(ctx, assets); err != nil {
		return err
	}
	if err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		_, err := j.readDetachedDestination(ctx)
		return err
	}); err != nil {
		return err
	}
	if err := j.releaseRollbackFinalizer(ctx); err != nil {
		return err
	}
	pod, claim, err := corootClickHouseFences(r.Rebind, r.FenceUser)
	if err != nil {
		return err
	}
	for _, step := range []struct {
		desired object
		receipt benchmarkFenceReceipt
	}{{claim, r.ClaimFence}, {pod, r.PodFence}} {
		if err := j.verifyOriginalClaimForRollback(ctx); err != nil {
			return err
		}
		if err := j.removeRollbackFence(ctx, step.desired, step.receipt); err != nil {
			return err
		}
	}
	if err := waitReadyWithin(ctx, 10*time.Minute, func(ctx context.Context) error {
		current, err := readCorootClickHouseSources(ctx, j.client)
		if err != nil {
			return err
		}
		if current.Controller != r.Stage.Before.Controller || current.Revision != r.Stage.Before.Revision ||
			providerRetentionDigest(current.Members[0].Volume) != providerRetentionDigest(r.Stage.Before.Members[0].Volume) ||
			providerRetentionDigest(current.Members[1].Volume) != providerRetentionDigest(r.Stage.Before.Members[1].Volume) {
			return errors.Join(errReadinessTerminal, errCorootClickHouseCutover)
		}
		_, err = observeCorootClickHouse(ctx, j.client, r.AttemptSource)
		return err
	}); err != nil {
		return err
	}
	r.Rollback = "source-ready"
	return j.write(ctx, r)
}

func (j *corootClickHouseCutoverJournal) reconcileCreationForRollback(ctx context.Context) error {
	r := j.record
	if r.Creating == "" {
		return nil
	}
	kind, desired, err := r.creationAsset()
	if err != nil {
		return err
	}
	current, err := j.client.get(ctx, kind, text(desired, "metadata", "namespace"), text(desired, "metadata", "name"), true)
	if err != nil {
		return err
	}
	if current != nil {
		return j.recordCreatedAsset(ctx, kind, current, desired)
	}
	r.Creating = ""
	return j.write(ctx, r)
}

func (j corootClickHouseCutoverJournal) verifyOriginalClaimForRollback(ctx context.Context) error {
	r := j.record.Rebind
	claim, err := j.client.get(ctx, "persistentvolumeclaim", corootClickHouseNamespace, r.OriginalClaim.Name, false)
	if err != nil || !recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", corootClickHouseNamespace) ||
		benchmarkIdentity(claim) != r.OriginalClaim || !providerRWOFilesystem(claim) ||
		text(claim, "status", "phase") != "Bound" || text(claim, "spec", "storageClassName") != "hcloud" ||
		text(claim, "spec", "volumeName") != r.OriginalPV.Name {
		return errors.Join(err, errCorootClickHouseCutover)
	}
	pv, err := j.client.get(ctx, "persistentvolume", "", r.OriginalPV.Name, false)
	if err != nil || text(pv, "status", "phase") != "Bound" ||
		!keeperRetainedPVBinding(pv, r.OriginalPV, r.OriginalClaim, "hcloud", hetznerCSIDriver, r.ProviderID) {
		return errors.Join(err, errCorootClickHouseCutover)
	}
	_, err = j.readProviderOriginal(ctx)
	return err
}

func (j corootClickHouseCutoverJournal) removeRollbackFence(ctx context.Context, desired object, receipt benchmarkFenceReceipt) error {
	if receipt.PolicyUID != "" {
		return removeOwnedStorageFence(ctx, j.client, j.record.AttemptSource, desired, receipt, corootClickHouseCopyOwner)
	}
	name := text(desired, "metadata", "name")
	for _, kind := range []string{keeperBindingKind, keeperPolicyKind} {
		actual, err := j.client.get(ctx, kind, "", name, true)
		if err != nil || actual != nil {
			return errors.Join(err, errCorootClickHouseCutover)
		}
	}
	return nil
}

func (j corootClickHouseCutoverJournal) retireRollbackCopyControls(ctx context.Context, assets corootClickHouseCopyResources) error {
	r := j.record
	gateName := text(assets.Gate, "metadata", "name")
	gate, err := j.client.get(ctx, "configmap", corootClickHouseNamespace, gateName, true)
	if err != nil {
		return err
	}
	if gate != nil {
		if benchmarkIdentity(gate) != r.CopyGate ||
			(!matchesCorootClickHouseCopyGate(gate, assets.Gate, "hold") &&
				!matchesCorootClickHouseCopyGate(gate, assets.Gate, r.Run+":"+r.Source)) {
			return errCorootClickHouseCutover
		}
		if err := removeScratch(ctx, j.client, r.AttemptSource, "configmap", corootClickHouseNamespace,
			"/api/v1/namespaces/"+corootClickHouseNamespace+"/configmaps/"+gateName, gate); err != nil {
			return err
		}
	}
	name := text(assets.Isolation, "metadata", "name")
	policy, err := j.client.get(ctx, "ciliumnetworkpolicy.cilium.io", corootClickHouseNamespace, name, true)
	if err != nil || policy == nil {
		return err
	}
	if benchmarkIdentity(policy) != r.CopyIsolation ||
		!reflect.DeepEqual(value(policy, "spec"), value(assets.Isolation, "spec")) ||
		text(policy, "metadata", "annotations", corootClickHouseCopyOwner) != r.Run+":"+r.Source {
		return errCorootClickHouseCutover
	}
	return removeScratch(ctx, j.client, r.AttemptSource, "ciliumnetworkpolicy.cilium.io", corootClickHouseNamespace,
		"/apis/cilium.io/v2/namespaces/"+corootClickHouseNamespace+"/ciliumnetworkpolicies/"+name, policy)
}

func (j corootClickHouseCutoverJournal) releaseRollbackFinalizer(ctx context.Context) error {
	r := j.record
	member := r.Stage.Before.Members[r.Stage.Ordinal]
	return waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		pod, err := j.client.get(ctx, "pod", corootClickHouseNamespace, member.Pod.Name, true)
		if err != nil || pod == nil || value(pod, "metadata", "finalizers") == nil {
			return err
		}
		finalizers, _ := value(pod, "metadata", "finalizers").([]any)
		if !corootClickHousePodMatchesMember(pod, member) || len(finalizers) != 1 || finalizers[0] != corootClickHouseCopyFinalizer {
			return errors.Join(errReadinessTerminal, errCorootClickHouseShutdown)
		}
		if value(pod, "metadata", "deletionTimestamp") != nil {
			statuses, _ := value(pod, "status", "containerStatuses").([]any)
			if len(statuses) != 1 {
				return errCorootClickHouseShutdown
			}
			status, _ := statuses[0].(object)
			if text(status, "state", "terminated", "containerID") != member.Process.Container {
				return errCorootClickHouseShutdown
			}
		}
		if err := sourceCurrent(ctx, j.client.run, r.AttemptSource); err != nil {
			return errors.Join(errReadinessTerminal, err)
		}
		return j.client.patch(ctx, "pod", corootClickHouseNamespace, pod,
			object{"op": "test", "path": "/metadata/finalizers", "value": []any{corootClickHouseCopyFinalizer}},
			object{"op": "remove", "path": "/metadata/finalizers"})
	})
}
