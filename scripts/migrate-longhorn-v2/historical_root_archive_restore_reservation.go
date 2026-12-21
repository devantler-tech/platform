package main

import (
	"context"
	"errors"
	"fmt"
	"time"
)

const historicalRootRestoreIntentName = "historical-root-restore-intent"

func historicalRootRestoreIntent(archive historicalRootOffsiteArchive, run, source string) object {
	return object{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": archive.Destination.Assets.metadata(historicalRootRestoreIntentName), "immutable": true,
		"data": object{"binding": archive.Proof.Binding, "backup-receipt-uid": archive.Record.UID,
			"workflow-run": run, "source": source, "restore-namespace": historicalRootRestorePrefix + run}}
}

func reserveHistoricalRootRestore(ctx context.Context, c client, archive historicalRootOffsiteArchive,
	namespace, run, source string,
) (benchmarkResource, error) {
	var zero benchmarkResource
	if c.context != "admin@prod" || !validBenchmarkOwner(run, source) || namespace != historicalRootRestorePrefix+run ||
		!archive.Proof.valid() || !isolationUID.MatchString(archive.Record.UID) {
		return zero, errHistoricalRootRestore
	}
	scope := archive.Destination.Assets.scope()
	before, err := c.get(ctx, "configmap", scope, historicalRootRestoreIntentName, true)
	if err != nil {
		return zero, errHistoricalRootRestore
	}
	desired := historicalRootRestoreIntent(archive, run, source)
	if before != nil {
		if historicalRootReopenedMatches(before, desired) {
			return benchmarkIdentity(before), nil
		}
		if err := c.clearUnstartedHistoricalRootRestore(ctx, archive, before, run, source); err != nil {
			return zero, err
		}
	}
	created, writeErr := c.create(ctx, source, desired)
	seen, err := c.get(ctx, "configmap", scope, historicalRootRestoreIntentName, false)
	if err != nil || !historicalRootReopenedMatches(seen, desired) ||
		(created != nil && benchmarkIdentity(seen) != benchmarkIdentity(created)) {
		return zero, errors.Join(errHistoricalRootRestore, writeErr, err)
	}
	return benchmarkIdentity(seen), nil
}

// An earlier workflow may stop after reserving the replay and before creating
// any controls or storage. Replace only that exact unused reservation. A
// partial or completed replay stays pinned to its original owner.
func (c client) clearUnstartedHistoricalRootRestore(ctx context.Context, archive historicalRootOffsiteArchive,
	before object, run, source string,
) error {
	priorRun, priorSource := text(before, "data", "workflow-run"), text(before, "data", "source")
	if !validBenchmarkOwner(priorRun, priorSource) || priorRun == run ||
		!historicalRootReopenedMatches(before, historicalRootRestoreIntent(archive, priorRun, priorSource)) ||
		value(before, "metadata", "ownerReferences") != nil || value(before, "metadata", "finalizers") != nil {
		return errHistoricalRootRestore
	}
	prior, err := readFinishedWorkflowRun(ctx, c, priorRun, priorSource, false,
		func(path string) bool { return path == historicalRootArchiveWorkflow })
	if err != nil || prior.Attempt != 1 {
		return errHistoricalRootRestore
	}
	switch prior.Conclusion {
	case "cancelled", "failure", "timed_out":
	default:
		return errHistoricalRootRestore
	}
	if err := verifyHistoricalRootReviewedRevision(ctx, c, source, priorSource,
		historicalRootArchiveWorkflow, "scripts/migrate-longhorn-v2/historical_root_archive_restore_assets.go"); err != nil {
		return errHistoricalRootRestore
	}
	scope := archive.Destination.Assets.scope()
	if err := c.requireUnusedHistoricalRootRestore(ctx, scope, priorRun); err != nil {
		return err
	}
	path := "/api/v1/namespaces/" + scope + "/configmaps/" + historicalRootRestoreIntentName
	if err := c.deleteObserved(ctx, source, path, before); err != nil {
		return errors.Join(errHistoricalRootRestore, err)
	}
	return waitReadyWithin(ctx, time.Minute, func(ctx context.Context) error {
		seen, err := c.get(ctx, "configmap", scope, historicalRootRestoreIntentName, true)
		if err != nil {
			return errors.Join(errHistoricalRootRestore, err)
		}
		if seen == nil {
			return nil
		}
		if benchmarkIdentity(seen) != benchmarkIdentity(before) {
			return errors.Join(errHistoricalRootRestore, errReadinessTerminal)
		}
		return errHistoricalRootRestore
	})
}

func (c client) requireUnusedHistoricalRootRestore(ctx context.Context, scope, priorRun string) error {
	namespace := historicalRootRestorePrefix + priorRun
	occupied := fmt.Errorf("%w: the prior restore still has resources or a verification receipt", errHistoricalRootRestore)
	for _, target := range []struct{ kind, namespace, name string }{
		{"validatingadmissionpolicies", "", namespace},
		{"validatingadmissionpolicybindings", "", namespace},
		{"namespace", "", namespace},
		{"restores.velero.io", "velero", namespace},
		{"configmap", "velero", namespace + "-modifiers"},
		{"configmap", scope, "historical-root-restored-" + priorRun},
		{"configmap", scope, "historical-root-restore-retired-" + priorRun},
	} {
		found, err := c.get(ctx, target.kind, target.namespace, target.name, true)
		if err != nil {
			return errors.Join(errHistoricalRootRestore, err)
		}
		if found != nil {
			return occupied
		}
	}
	volumes, err := c.list(ctx, "persistentvolumes", "")
	if err != nil || !recoveredStorageInventory(volumes, "v1", "PersistentVolume", "") {
		return errors.Join(errHistoricalRootRestore, err)
	}
	for _, volume := range volumes {
		if text(volume, "spec", "claimRef", "namespace") == namespace {
			return occupied
		}
	}
	longhorn, err := c.list(ctx, "volumes.longhorn.io", "longhorn-system")
	if err != nil || !recoveredStorageInventory(longhorn, "longhorn.io/v1beta2", "Volume", "longhorn-system") {
		return errors.Join(errHistoricalRootRestore, err)
	}
	for _, volume := range longhorn {
		if text(volume, "status", "kubernetesStatus", "namespace") == namespace {
			return occupied
		}
	}
	transfers, err := c.list(ctx, "podvolumerestores.velero.io", "velero")
	if err != nil || !recoveredStorageInventory(transfers, "velero.io/v1", "PodVolumeRestore", "velero") {
		return errors.Join(errHistoricalRootRestore, err)
	}
	for _, transfer := range transfers {
		if text(transfer, "spec", "pod", "namespace") == namespace ||
			text(transfer, "metadata", "labels", "velero.io/restore-name") == namespace {
			return occupied
		}
	}
	return nil
}
