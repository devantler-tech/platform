package main

import (
	"context"
	"errors"
	"slices"
	"time"
)

func runOpenBaoStageRetirement(ctx context.Context, c client, input openBaoStageRetirementInput, token, run, source string) error {
	if c.context != "admin@prod" || token == "" || input.disk < 0 || input.disk > 1 || !validBenchmarkOwner(run, source) {
		return errOpenBaoProviderStorage
	}
	activation := temporaryV2Activation{c: c, source: source, owner: run, pools: c.inventoryPools}
	capacity, err := activation.observeRecoveryStorage(ctx, nil)
	if err != nil {
		return err
	}
	selection, storage, err := readOpenBaoStageCustody(ctx, c, input.member, input.archivedRun, token, capacity.Disks)
	if err != nil {
		return err
	}
	target := selection.destinations[input.disk]
	j, err := readOpenBaoStageRetirementJournal(ctx, c, input, target, selection.serving.Plan.Run, run, source)
	if err != nil {
		return err
	}
	policies, err := openBaoStageRetirementFences(target)
	if err != nil {
		return err
	}
	phase := j.receipt.Progress.Phase
	if phase != openBaoStageRetired {
		stage := uniqueOpenBaoObject(storage.claims, target.StagingClaim.Name)
		if !openBaoStageRemovalInProgress(phase, stage, target.StagingClaim) {
			if err := j.reclaimStagedClaim(ctx, policies, input, selection, token, capacity.Disks); err != nil {
				return err
			}
		}
		if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
			if _, err := j.current(ctx); err != nil {
				return errors.Join(errReadinessTerminal, err)
			}
			return verifyOpenBaoRetiredStagingAssets(ctx, c, target)
		}); err != nil {
			return err
		}
	}
	current, _, err := readOpenBaoStageCustody(ctx, c, input.member, input.archivedRun, token, capacity.Disks)
	if err != nil || current != selection {
		return errOpenBaoProviderStorage
	}
	if err := verifyOpenBaoRetiredStagingAssets(ctx, c, target); err != nil {
		return err
	}
	if j.receipt.Progress.Phase != openBaoStageRetired {
		if err := j.setPhase(ctx, openBaoStageRetired); err != nil {
			return err
		}
	}
	if _, err := j.current(ctx); err != nil {
		return err
	}
	return j.removeFences(ctx, policies)
}

func openBaoStageRemovalInProgress(phase openBaoStageRetirementPhase, claim object, expected benchmarkResource) bool {
	return phase == openBaoStageRemovalRequested && (claim == nil ||
		(benchmarkIdentity(claim) == expected && text(claim, "metadata", "deletionTimestamp") != ""))
}

func (j *openBaoStageRetirementJournal) setPhase(ctx context.Context, phase openBaoStageRetirementPhase) error {
	next := j.receipt
	next.Progress.Phase = phase
	first := j.receipt.Progress.Phase == "" && phase == openBaoStageRetirementGuarded
	if !first && !canAdvanceOpenBaoStageRetirement(j.receipt.Progress, next.Progress) {
		return errOpenBaoProviderStorage
	}
	return j.advance(ctx, next)
}

func (j *openBaoStageRetirementJournal) reclaimStagedClaim(ctx context.Context, policies []object, input openBaoStageRetirementInput,
	selection openBaoStageRetirement, token string, disks []cnpgRecoveryDiskBinding) error {
	target := j.receipt.Progress.Target
	desired := openBaoStagingClaims(selection.archived.Plan.stagingOwner())[input.disk]
	observe := func(ctx context.Context) (nativeRestoreDetachedObservation, error) {
		actual, storage, err := readOpenBaoStageCustody(ctx, j.client, input.member, input.archivedRun, token, disks)
		if err != nil || actual != selection {
			return nativeRestoreDetachedObservation{}, errOpenBaoProviderStorage
		}
		claims, err := j.client.list(ctx, "persistentvolumeclaims", "*")
		if err != nil {
			return nativeRestoreDetachedObservation{}, err
		}
		allowDelete := j.receipt.Progress.Phase == openBaoStageReclaimRequested || j.receipt.Progress.Phase == openBaoStageRemovalRequested
		asset, err := readBoundOpenBaoRetirementAsset(ctx, j.client, target, storage, claims, desired, allowDelete)
		if err != nil {
			return nativeRestoreDetachedObservation{}, err
		}
		return asset, rebindOpenBaoStageCustody(ctx, j.client, input.member, input.archivedRun, selection)
	}
	first, err := observe(ctx)
	if err != nil {
		return err
	}
	if j.id == (benchmarkResource{}) {
		if err := j.begin(ctx); err != nil {
			return err
		}
	}
	if err := j.bindFences(ctx, policies); err != nil {
		return err
	}
	if err := j.proveFences(ctx, policies, first); err != nil {
		return err
	}
	if j.receipt.Progress.Phase == "" {
		if err := j.setPhase(ctx, openBaoStageRetirementGuarded); err != nil {
			return err
		}
	}
	if j.receipt.Progress.Phase == openBaoStageRetirementGuarded {
		if err := j.setPhase(ctx, openBaoStageReclaimRequested); err != nil {
			return err
		}
	}
	fresh, err := observe(ctx)
	if err != nil {
		return err
	}
	if j.receipt.Progress.Phase == openBaoStageReclaimRequested && text(fresh.PV, "spec", "persistentVolumeReclaimPolicy") == "Retain" {
		if _, err := j.current(ctx); err != nil {
			return err
		}
		if err := j.client.patch(ctx, "persistentvolume", "", fresh.PV,
			object{"op": "test", "path": "/spec/persistentVolumeReclaimPolicy", "value": "Retain"},
			object{"op": "replace", "path": "/spec/persistentVolumeReclaimPolicy", "value": "Delete"}); err != nil {
			return err
		}
	}
	if err := waitReadyWithin(ctx, time.Minute, func(ctx context.Context) error {
		var err error
		fresh, err = observe(ctx)
		if err != nil || !openBaoStagingCSIReady(fresh.PV) {
			return errOpenBaoProviderStorage
		}
		return nil
	}); err != nil {
		return err
	}
	if j.receipt.Progress.Phase == openBaoStageReclaimRequested {
		if err := j.setPhase(ctx, openBaoStageRemovalRequested); err != nil {
			return err
		}
	}
	if j.receipt.Progress.Phase != openBaoStageRemovalRequested {
		return errOpenBaoProviderStorage
	}
	if err := j.proveFences(ctx, policies, fresh); err != nil {
		return err
	}
	fresh, err = observe(ctx)
	if err != nil || !openBaoStagingCSIReady(fresh.PV) {
		return errOpenBaoProviderStorage
	}
	if _, err := j.current(ctx); err != nil {
		return err
	}
	return j.client.deleteObserved(ctx, j.source, "/api/v1/namespaces/"+openBaoNamespace+"/persistentvolumeclaims/"+target.StagingClaim.Name, fresh.Claim)
}

func openBaoStagingCSIReady(pv object) bool {
	finalizers, _ := value(pv, "metadata", "finalizers").([]any)
	return text(pv, "spec", "persistentVolumeReclaimPolicy") == "Delete" && slices.Contains(finalizers, any(csiReclaimFinalizer))
}

func verifyOpenBaoRetiredStagingAssets(ctx context.Context, c client, target openBaoStorageRebind) error {
	if !target.valid() {
		return errOpenBaoProviderStorage
	}
	groups, err := readNativeRestoreStorageGraph(ctx, c)
	if err != nil {
		return err
	}
	resources := map[string]benchmarkResource{
		"PersistentVolumeClaim": target.StagingClaim,
		"PersistentVolume":      target.DestinationPV,
		"LonghornVolume":        target.DestinationVolume,
	}
	if err := verifyNativeRestoreStorageAbsent(resources, groups); err != nil {
		return err
	}
	claims, err := c.list(ctx, "persistentvolumeclaims", "*")
	if err != nil {
		return err
	}
	for _, claim := range claims {
		id := benchmarkIdentity(claim)
		if id.UID == target.StagingClaim.UID ||
			(id.Namespace == openBaoNamespace && id.Name == target.StagingClaim.Name) ||
			text(claim, "spec", "volumeName") == target.DestinationPV.Name {
			return errOpenBaoProviderStorage
		}
	}
	return nil
}
