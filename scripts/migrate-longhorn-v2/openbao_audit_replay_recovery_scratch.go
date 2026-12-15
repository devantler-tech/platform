package main

import (
	"context"
	"time"
)

func retireInterruptedOpenBaoAuditKnownScratch(ctx context.Context, c client, record openBaoAuditReplayRecord, source string) error {
	assets, err := openBaoAuditRestoreAssets(record.Run, record.Evidence.Snapshot, "docker.io/velero/velero@sha256:"+record.HelperDigest)
	if err != nil || verifyInterruptedOpenBaoAuditTransferFinished(ctx, c, record, assets) != nil {
		return errOpenBaoAuditArchive
	}
	restored := openBaoAuditRestoration{
		Restore: record.Assets["restore"], Pod: record.Assets["restore-reader"], Claim: record.Assets["restore-claim"],
		PV: record.Assets["restored-pv"], Volume: record.Assets["restored-volume"],
	}
	reader, err := c.get(ctx, "pod", restored.Pod.Namespace, restored.Pod.Name, true)
	if err != nil || reader != nil && (benchmarkIdentity(reader) != restored.Pod || !recoveredNativeObject(reader, "v1", "Pod", restored.Pod.Namespace)) {
		return errOpenBaoAuditArchive
	}
	if reader != nil {
		path := "/api/v1/namespaces/" + restored.Pod.Namespace + "/pods/" + restored.Pod.Name
		if err := c.deleteObserved(ctx, source, path, reader); err != nil {
			return err
		}
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", restored.Claim.Namespace, restored.Claim.Name, true)
	if err != nil || claim != nil && benchmarkIdentity(claim) != restored.Claim {
		return errOpenBaoAuditArchive
	}
	if claim == nil || value(claim, "metadata", "deletionTimestamp") != nil {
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
	if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		return verifyOpenBaoAuditRestoredDetached(ctx, c, restored)
	}); err != nil {
		return err
	}
	pv, err := c.get(ctx, "persistentvolume", "", restored.PV.Name, false)
	if err != nil || benchmarkIdentity(pv) != restored.PV {
		return errOpenBaoAuditArchive
	}
	plan := openBaoAuditReplayPlan{Source: record.Evidence, Assets: assets}
	return reclaimOpenBaoAuditScratch(ctx, c, plan, restored, source, text(pv, "spec", "persistentVolumeReclaimPolicy"))
}
