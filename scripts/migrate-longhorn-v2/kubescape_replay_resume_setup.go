package main

import (
	"context"
	"slices"
	"time"
)

type kubescapePendingAsset struct {
	Role string
	ID   benchmarkResource
}

func (j kubescapeReplayJournal) pendingKubescapeAsset() (kubescapeReplayAssets, kubescapeReplayAsset, error) {
	var zero kubescapeReplayAsset
	index := len(j.Record.Assets)
	if index >= len(kubescapeReplayRoles) || j.Record.Pending != kubescapeReplayRoles[index] {
		return kubescapeReplayAssets{}, zero, errKubescapeReplayJournal
	}
	assets, err := j.Record.replayAssets()
	if err != nil {
		return kubescapeReplayAssets{}, zero, err
	}
	return assets, kubescapeReplayAssetList(assets, j.Record.asset("policy").UID)[index], nil
}

func (j kubescapeReplayJournal) observePendingKubescapeAsset(ctx context.Context, contextName string) (kubescapePendingAsset, error) {
	if j.Record.Pending == "" {
		return kubescapePendingAsset{}, nil
	}
	_, asset, err := j.pendingKubescapeAsset()
	if err != nil {
		return kubescapePendingAsset{}, err
	}
	name, namespace := text(asset.manifest, "metadata", "name"), text(asset.manifest, "metadata", "namespace")
	expected := append([]string{"--context=" + contextName, "--request-timeout=20s", "get", asset.resource, name, "--output=json"},
		namespaceArgs(namespace)...)
	expected = append(expected, "--ignore-not-found")
	c := client{context: contextName, run: func(ctx context.Context, data []byte, program string, args ...string) ([]byte, error) {
		if data != nil || program != "kubectl" || !slices.Equal(args, expected) {
			return nil, errKubescapeReplayJournal
		}
		return inventoryExecuteCommand(ctx, program, args...)
	}}
	return j.readPendingKubescapeAsset(ctx, c, asset)
}

func (j kubescapeReplayJournal) readPendingKubescapeAsset(ctx context.Context, c client, asset kubescapeReplayAsset) (kubescapePendingAsset, error) {
	role := j.Record.Pending
	name, namespace := text(asset.manifest, "metadata", "name"), text(asset.manifest, "metadata", "namespace")
	current, err := c.get(ctx, asset.resource, namespace, name, true)
	if err != nil {
		return kubescapePendingAsset{}, err
	}
	if current == nil {
		return kubescapePendingAsset{Role: role}, nil
	}
	id := benchmarkIdentity(current)
	started, startErr := time.Parse(time.RFC3339, j.Record.PendingAt)
	created, createErr := time.Parse(time.RFC3339Nano, text(current, "metadata", "creationTimestamp"))
	if startErr != nil || createErr != nil || created.Before(started) || !created.Before(j.Record.Archive.Expires) ||
		id.UID == j.ID.UID || !kubescapeReplayAssetMatches(current, asset, id, j.Record.Request.Run) {
		return kubescapePendingAsset{}, errKubescapeReplayJournal
	}
	return kubescapePendingAsset{Role: role, ID: id}, nil
}

func (j *kubescapeReplayJournal) resumeKubescapeSetup(ctx context.Context, c client, expected kubescapePendingAsset) error {
	if len(j.Record.Assets) == len(kubescapeReplayRoles) {
		if expected != (kubescapePendingAsset{}) {
			return errKubescapeReplayJournal
		}
		return nil
	}
	ctx, cancel := context.WithDeadline(ctx, j.Record.Archive.Expires)
	defer cancel()
	executor, err := j.execution()
	if err != nil || j.Record.Recovery == nil {
		return errKubescapeReplayJournal
	}
	if err := c.verifyKubescapeReplayArchive(ctx, j.Record.Archive); err != nil {
		return err
	}
	assets, err := j.Record.replayAssets()
	if err != nil {
		return err
	}
	if expected.Role != j.Record.Pending {
		return errKubescapeReplayJournal
	}
	adoptingRestore := expected.Role == "restore" && expected.ID != (benchmarkResource{})
	if err := j.verifyInstalledKubescapeAssets(ctx, c, assets, adoptingRestore); err != nil {
		return err
	}
	if adoptingRestore {
		// Once Velero has accepted the exact Restore, resuming may observe
		// its allocated volume but must never start another allocation.
		return j.finishPendingKubescapeAsset(ctx, c, kubescapeReplayPlan{}, expected)
	}
	runtime, err := captureNativeRestoreVelero(ctx, c, executor.Source)
	if err != nil || runtime != j.Record.Runtime {
		return errKubescapeReplayPreflight
	}
	if err := c.verifyStorageMigrationRelease(ctx, executor.PlatformDigest); err != nil {
		return err
	}
	if err := verifyActualBudgetRestoreClass(ctx, c); err != nil {
		return err
	}
	activation := temporaryV2Activation{c: c, source: executor.Source, owner: executor.Run, pools: c.inventoryPools}
	size := text(assets.Restore.claim, "spec", "resources", "requests", "storage")
	storage, err := activation.recoveryClaimStorage(ctx, size)
	if err != nil || !recoveryJSONEqual(storage, j.Record.Storage) {
		return errKubescapeReplayPreflight
	}
	plan := kubescapeReplayPlan{Archive: j.Record.Archive, Assets: assets}
	if expected.Role != "" {
		if err := j.finishPendingKubescapeAsset(ctx, c, plan, expected); err != nil {
			return err
		}
	}
	return j.installRemaining(ctx, c, plan)
}

func (j *kubescapeReplayJournal) finishPendingKubescapeAsset(ctx context.Context, c client, plan kubescapeReplayPlan, expected kubescapePendingAsset) error {
	_, asset, err := j.pendingKubescapeAsset()
	if err != nil {
		return err
	}
	latest, err := j.readPendingKubescapeAsset(ctx, c, asset)
	if err != nil || latest != expected {
		return errKubescapeReplayJournal
	}
	if latest.ID != (benchmarkResource{}) {
		return j.advance(ctx, c, latest.Role, latest.ID)
	}
	if err := j.qualifyNextKubescapeAsset(ctx, c, plan, latest.Role); err != nil {
		return err
	}
	return j.createPendingKubescapeAsset(ctx, c, asset, latest.Role)
}
