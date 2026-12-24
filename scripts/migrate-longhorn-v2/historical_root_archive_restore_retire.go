package main

import (
	"context"
	"errors"
	"time"

	"github.com/devantler-tech/platform/internal/namespaceinventory"
)

func retireHistoricalRootRestore(ctx context.Context, c client, source, run string, archive historicalRootOffsiteArchive,
	plan historicalRootRestorePlan, policy object, controls historicalRootRestoreControls,
	result historicalRootRestoreResult, restore, verification benchmarkResource,
) error {
	if !validBenchmarkOwner(run, source) || plan.Isolation.Namespace != historicalRootRestorePrefix+run ||
		controls.Claim.UID == archive.Destination.Claim.UID || result.PV.Name == archive.Destination.PV.Name ||
		result.PV.UID == archive.Destination.PV.UID || result.Volume.Name == archive.Destination.V2.Name ||
		result.Volume.UID == archive.Destination.V2.UID || verification.Namespace != archive.Destination.Assets.scope() ||
		verification.Name != "historical-root-restored-"+run || !isolationUID.MatchString(verification.UID) {
		return errHistoricalRootRestore
	}
	if err := archive.rebind(ctx, c); err != nil {
		return err
	}
	storage := filesystemReplayStorage{Restore: restore, Pod: result.Pod, Claim: controls.Claim, PV: result.PV, Volume: result.Volume}
	read := func(ctx context.Context, reclaim string) (object, object, error) {
		return readHistoricalRootRetirementStorage(ctx, c, archive, plan, storage, verification, run, reclaim)
	}
	if err := reclaimFilesystemReplayScratch(ctx, c, source, "Retain", storage, read, errHistoricalRootRestore); err != nil {
		return err
	}
	if err := removeHistoricalRootRestoreControls(ctx, c, source, run, plan, policy, controls); err != nil {
		return err
	}
	if err := archive.rebind(ctx, c); err != nil {
		return err
	}
	if err := archive.Destination.detached(ctx, c); err != nil {
		return err
	}
	return recordHistoricalRootRestoreRetired(ctx, c, archive, run, source, verification)
}

func readHistoricalRootRetirementStorage(ctx context.Context, c client, archive historicalRootOffsiteArchive,
	plan historicalRootRestorePlan, storage filesystemReplayStorage, verification benchmarkResource, run, reclaim string,
) (object, object, error) {
	seen, err := c.get(ctx, "configmap", verification.Namespace, verification.Name, false)
	if err != nil || benchmarkIdentity(seen) != verification || value(seen, "immutable") != true ||
		text(seen, "data", "backup-receipt-uid") != archive.Record.UID || text(seen, "data", "binding") != archive.Proof.Binding ||
		text(seen, "data", "workflow-run") != run || text(seen, "data", "restore-uid") != storage.Restore.UID ||
		text(seen, "data", "claim-uid") != storage.Claim.UID || text(seen, "data", "pv-uid") != storage.PV.UID ||
		text(seen, "data", "volume-uid") != storage.Volume.UID {
		return nil, nil, errHistoricalRootRestore
	}
	pods, err := c.list(ctx, "pods", plan.Isolation.Namespace)
	if err != nil || pods == nil || len(pods) != 0 {
		return nil, nil, errHistoricalRootRestore
	}
	if err := archive.Destination.detached(ctx, c); err != nil {
		return nil, nil, err
	}
	match := func(claim object) bool {
		return historicalRootRestoreClaimMatches(claim, plan.Assets.claim, storage.Claim) &&
			text(claim, "status", "phase") == "Bound" && text(claim, "spec", "volumeName") == storage.PV.Name
	}
	return readFilesystemReplayDetachedScratch(ctx, c, storage, historicalRootReplayClaim, plan.Isolation.Namespace,
		reclaim, match, errHistoricalRootRestore)
}

func removeHistoricalRootRestoreControls(ctx context.Context, c client, source, run string,
	plan historicalRootRestorePlan, policy object, controls historicalRootRestoreControls,
) error {
	mods, err := c.get(ctx, "configmap", controls.Mods.Namespace, controls.Mods.Name, false)
	if err != nil || !openBaoAuditReplayAssetMatches(mods, plan.Assets.modifiers, controls.Mods) {
		return errHistoricalRootRestore
	}
	if err := c.deleteObserved(ctx, source, "/api/v1/namespaces/velero/configmaps/"+controls.Mods.Name, mods); err != nil {
		return err
	}
	namespace, err := readEmptyFilesystemReplayNamespace(ctx, c, run, "", controls.Namespace, controls.Network, plan.Assets.namespace,
		namespaceinventory.ObserveHistoricalRootReplay, errHistoricalRootRestore)
	if err != nil {
		return err
	}
	if _, err := observeBenchmarkReferenceFence(ctx, c, policy, controls.Fence); err != nil {
		return err
	}
	if err := c.deleteObserved(ctx, source, "/api/v1/namespaces/"+controls.Namespace.Name, namespace); err != nil {
		return err
	}
	if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		seen, err := c.get(ctx, "namespace", "", controls.Namespace.Name, true)
		if err != nil || seen != nil {
			return errHistoricalRootRestore
		}
		return nil
	}); err != nil {
		return err
	}
	return c.removeCorootPrometheusFence(ctx, source, policy, controls.Fence, errHistoricalRootRestore)
}

func recordHistoricalRootRestoreRetired(ctx context.Context, c client, archive historicalRootOffsiteArchive,
	run, source string, verification benchmarkResource,
) error {
	a := archive.Destination.Assets
	name := "historical-root-restore-retired-" + run
	verified, err := c.get(ctx, "configmap", verification.Namespace, verification.Name, false)
	if err != nil || benchmarkIdentity(verified) != verification || value(verified, "immutable") != true {
		return errHistoricalRootRestore
	}
	desired := object{"apiVersion": "v1", "kind": "ConfigMap", "metadata": a.metadata(name), "immutable": true,
		"data": object{"binding": archive.Proof.Binding, "digest": archive.Proof.Digest,
			"backup-receipt-uid": archive.Record.UID, "workflow-run": run, "source": source, "restore-receipt-uid": verification.UID}}
	created, writeErr := c.create(ctx, source, desired)
	seen, err := c.get(ctx, "configmap", a.scope(), name, false)
	if err != nil || !historicalRootReopenedMatches(seen, desired) ||
		created != nil && benchmarkIdentity(seen) != benchmarkIdentity(created) {
		return errors.Join(err, writeErr, errHistoricalRootRestore)
	}
	return nil
}
