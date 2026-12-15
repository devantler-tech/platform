package main

import (
	"context"
	"time"
)

func (j *openBaoAuditReplayJournal) retireAuditScratch(ctx context.Context, c client, plan openBaoAuditReplayPlan,
	restored openBaoAuditRestoration) error {
	if !j.record.OriginalReturned || j.record.ScratchReclaim || plan.Source != j.record.Evidence ||
		restored.Claim != j.record.Assets["restore-claim"] || restored.PV != j.record.Assets["restored-pv"] ||
		restored.Volume != j.record.Assets["restored-volume"] || restored.PV == plan.Source.Original.Disk.PV {
		return errOpenBaoAuditArchive
	}
	mount := j.record.Assets["comparator"]
	if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		pod, err := c.get(ctx, "pod", mount.Namespace, mount.Name, true)
		if err != nil || pod != nil {
			return errOpenBaoAuditArchive
		}
		return verifyOpenBaoAuditRestoredDetached(ctx, c, restored)
	}); err != nil {
		return err
	}
	_, _, err := readOpenBaoAuditDetachedScratch(ctx, c, plan, restored, "Retain")
	if err != nil {
		return err
	}
	next := j.record
	next.ScratchReclaim = true
	if err := j.save(ctx, c, next); err != nil {
		return err
	}
	if err := reclaimOpenBaoAuditScratch(ctx, c, plan, restored, j.record.Source, "Retain"); err != nil {
		return err
	}
	original, err := c.readOpenBaoAuditOriginal(ctx, plan.Source.Snapshot.Pod.Name)
	if err != nil || original != plan.Source.Original {
		return errOpenBaoAuditArchive
	}
	next = j.record
	next.ScratchRetired = true
	return j.save(ctx, c, next)
}

func reclaimOpenBaoAuditScratch(ctx context.Context, c client, plan openBaoAuditReplayPlan, restored openBaoAuditRestoration, source, reclaim string) error {
	read := func(ctx context.Context, policy string) (object, object, error) {
		return readOpenBaoAuditDetachedScratch(ctx, c, plan, restored, policy)
	}
	return reclaimFilesystemReplayScratch(ctx, c, source, reclaim, restored, read, errOpenBaoAuditArchive)
}

func reclaimFilesystemReplayScratch(ctx context.Context, c client, source, reclaim string, restored filesystemReplayStorage,
	read func(context.Context, string) (object, object, error), refused error,
) error {
	return reclaimFilesystemReplayScratchWithPermit(ctx, c, source, reclaim, restored, read, refused, nil)
}

type filesystemReplayWritePermit func(context.Context) (context.Context, context.CancelFunc, error)

func reclaimFilesystemReplayScratchWithPermit(ctx context.Context, c client, source, reclaim string, restored filesystemReplayStorage,
	read func(context.Context, string) (object, object, error), refused error, permit filesystemReplayWritePermit,
) error {
	pv, _, err := read(ctx, reclaim)
	if err != nil || sourceCurrent(ctx, c.run, source) != nil {
		return refused
	}
	if reclaim == "Retain" {
		if err := writeFilesystemReplayScratch(ctx, permit, func(ctx context.Context) error {
			return patchFilesystemReplayReclaimPolicy(ctx, c, pv, "Retain", "Delete")
		}); err != nil {
			return err
		}
	}
	var claim object
	if err := waitReadyWithin(ctx, time.Minute, func(ctx context.Context) error {
		currentPV, currentClaim, err := read(ctx, "Delete")
		if err != nil || !openBaoStagingCSIReady(currentPV) {
			return refused
		}
		claim = currentClaim
		return nil
	}); err != nil {
		return err
	}
	path := "/api/v1/namespaces/" + restored.Claim.Namespace + "/persistentvolumeclaims/" + restored.Claim.Name
	if err := writeFilesystemReplayScratch(ctx, permit, func(ctx context.Context) error {
		return c.deleteObserved(ctx, source, path, claim)
	}); err != nil {
		return err
	}
	resources := map[string]benchmarkResource{
		"PersistentVolumeClaim": restored.Claim, "PersistentVolume": restored.PV, "LonghornVolume": restored.Volume,
	}
	return waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		graph, err := readNativeRestoreStorageGraph(ctx, c)
		if err != nil {
			return err
		}
		return verifyNativeRestoreStorageAbsent(resources, graph)
	})
}

func writeFilesystemReplayScratch(ctx context.Context, permit filesystemReplayWritePermit, write func(context.Context) error) error {
	if permit == nil {
		return write(ctx)
	}
	allowed, cancel, err := permit(ctx)
	if err != nil {
		return err
	}
	defer cancel()
	return write(allowed)
}

func patchFilesystemReplayReclaimPolicy(ctx context.Context, c client, pv object, from, to string) error {
	return c.patch(ctx, "persistentvolume", "", pv,
		object{"op": "test", "path": "/spec/claimRef", "value": valueObject(pv, "spec", "claimRef")},
		object{"op": "test", "path": "/spec/persistentVolumeReclaimPolicy", "value": from},
		object{"op": "replace", "path": "/spec/persistentVolumeReclaimPolicy", "value": to})
}

func readOpenBaoAuditDetachedScratch(ctx context.Context, c client, plan openBaoAuditReplayPlan,
	restored openBaoAuditRestoration, policy string) (object, object, error) {
	match := func(claim object) bool {
		return openBaoAuditRestoredClaimMatches(claim, plan.Assets.claim, plan.Source.Snapshot)
	}
	return readFilesystemReplayDetachedScratch(ctx, c, restored, openBaoAuditRestoreClaim,
		text(plan.Assets.claim, "metadata", "namespace"), policy, match, errOpenBaoAuditArchive)
}

func readFilesystemReplayDetachedScratch(ctx context.Context, c client, restored filesystemReplayStorage,
	claimName, namespace, policy string, matchClaim func(object) bool, refused error,
) (object, object, error) {
	if !stageResourceMatches(restored.Claim, claimName, namespace) ||
		!stageResourceMatches(restored.PV, "pvc-"+restored.Claim.UID, "") ||
		!stageResourceMatches(restored.Volume, restored.PV.Name, "longhorn-system") ||
		(policy != "Retain" && policy != "Delete") || verifyFilesystemReplayDetached(ctx, c, restored, refused) != nil {
		return nil, nil, refused
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", restored.Claim.Namespace, restored.Claim.Name, false)
	if err != nil || benchmarkIdentity(claim) != restored.Claim || !matchClaim(claim) {
		return nil, nil, refused
	}
	claims, err := c.list(ctx, "persistentvolumeclaims", "*")
	if err != nil || claims == nil {
		return nil, nil, refused
	}
	references := 0
	for _, candidate := range claims {
		if text(candidate, "spec", "volumeName") != restored.PV.Name {
			continue
		}
		if benchmarkIdentity(candidate) != restored.Claim || text(candidate, "metadata", "resourceVersion") != text(claim, "metadata", "resourceVersion") {
			return nil, nil, refused
		}
		references++
	}
	if references != 1 {
		return nil, nil, refused
	}
	pvs, err := c.list(ctx, "persistentvolumes", "")
	if err != nil || !recoveredStorageInventory(pvs, "v1", "PersistentVolume", "") {
		return nil, nil, refused
	}
	var pv object
	for _, candidate := range pvs {
		id := benchmarkIdentity(candidate)
		if id.Name != restored.PV.Name && text(candidate, "spec", "csi", "volumeHandle") != restored.Volume.Name {
			continue
		}
		if pv != nil || id != restored.PV || text(candidate, "spec", "csi", "driver") != "driver.longhorn.io" ||
			text(candidate, "spec", "csi", "volumeHandle") != restored.Volume.Name ||
			text(candidate, "spec", "claimRef", "uid") != restored.Claim.UID || text(candidate, "spec", "claimRef", "name") != restored.Claim.Name ||
			text(candidate, "spec", "claimRef", "namespace") != restored.Claim.Namespace ||
			text(candidate, "spec", "storageClassName") != "longhorn-v2" || text(candidate, "spec", "persistentVolumeReclaimPolicy") != policy ||
			text(candidate, "status", "phase") != "Bound" || !providerRWOFilesystem(candidate) {
			return nil, nil, refused
		}
		pv = candidate
	}
	if pv == nil {
		return nil, nil, refused
	}
	return pv, claim, nil
}
