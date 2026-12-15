package main

import (
	"context"
	"errors"
	"os"
	"time"
)

func authorizeKubescapeReplay(getenv func(string) string, request kubescapeReplayRequest) error {
	if !validBenchmarkOwner(request.Run, request.Source) || !retentionDigest.MatchString(request.Confirmation) ||
		request.Run != getenv("GITHUB_RUN_ID") || request.Source != getenv("GITHUB_SHA") ||
		getenv("LONGHORN_V2_OPERATION") != kubescapeReplayRestoreOperation ||
		getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" {
		return errKubescapeReplayPreflight
	}
	return authorizeWorkflow(getenv, kubescapeReplayRestoreOperation+":"+request.Confirmation)
}

// Establish the isolated restore and leave the exact new Restore receipt for
// the protected result reader. This stage never changes the serving claim.
func startKubescapeReplayRestore(ctx context.Context, c client, request kubescapeReplayRequest) (kubescapeReplayJournal, error) {
	var zero kubescapeReplayJournal
	if err := authorizeKubescapeReplay(os.Getenv, request); err != nil {
		return zero, err
	}
	plan, err := prepareKubescapeReplay(ctx, c, request)
	if err != nil {
		return zero, err
	}
	ctx, cancel := context.WithDeadline(ctx, plan.Archive.Expires)
	defer cancel()
	journal, err := openKubescapeReplayJournal(ctx, c, kubescapeReplayRecord{
		Request: request, Archive: plan.Archive, Runtime: plan.Runtime, Storage: plan.Storage,
		Executor: plan.Executor, Assets: []benchmarkResource{},
	})
	if err != nil {
		return journal, err
	}
	for _, control := range kubescapeReplayRoles[:len(kubescapeReplayRoles)-1] {
		if control == "witness" {
			// Prove admission before allocating scratch resources. Repeat it
			// after the other controls are installed and just before Restore.
			if err := journal.proveAdmission(ctx, c, plan); err != nil {
				return journal, err
			}
		}
		if err := journal.createAsset(ctx, c, plan.Assets, control); err != nil {
			return journal, err
		}
	}
	if err := journal.verifyRestoreAdmission(ctx, c, plan); err != nil {
		return journal, err
	}
	err = journal.createAsset(ctx, c, plan.Assets, "restore")
	return journal, err
}

func kubescapeReplayAssetMatches(current object, asset kubescapeReplayAsset, id benchmarkResource, run string) bool {
	if text(asset.manifest, "kind") == "Restore" {
		return filesystemReplayRestoreMatches(current, asset.manifest, id, kubescapeReplayOwner, run)
	}
	return openBaoAuditReplayAssetMatches(current, asset.manifest, id)
}

func (j *kubescapeReplayJournal) createAsset(ctx context.Context, c client, assets kubescapeReplayAssets, role string) error {
	i := len(j.Record.Assets)
	if j.Record.Pending != "" || i >= len(kubescapeReplayRoles) || kubescapeReplayRoles[i] != role {
		return errKubescapeReplayJournal
	}
	asset := kubescapeReplayAssetList(assets, j.Record.asset("policy").UID)[i]
	name, namespace := text(asset.manifest, "metadata", "name"), text(asset.manifest, "metadata", "namespace")
	before, err := c.get(ctx, asset.resource, namespace, name, true)
	if err != nil || before != nil {
		return errors.Join(err, errKubescapeReplayJournal)
	}
	if err := j.advance(ctx, c, role, benchmarkResource{}); err != nil {
		return err
	}
	created, err := c.create(ctx, j.Record.Request.Source, asset.manifest)
	if err != nil {
		return err
	}
	id := benchmarkIdentity(created)
	current, err := c.get(ctx, asset.resource, namespace, name, false)
	if err != nil || !kubescapeReplayAssetMatches(current, asset, id, j.Record.Request.Run) {
		return errors.Join(err, errKubescapeReplayJournal)
	}
	return j.advance(ctx, c, role, id)
}

func (j kubescapeReplayJournal) proveAdmission(ctx context.Context, c client, plan kubescapeReplayPlan) error {
	request := j.Record.Request
	receipt := benchmarkFenceReceipt{PolicyUID: j.Record.asset("policy").UID, BindingUID: j.Record.asset("binding").UID}
	return proveKubescapeReplayAdmission(ctx, c, request.Run, request.Source, plan, receipt)
}

func (j kubescapeReplayJournal) verifyRestoreAdmission(ctx context.Context, c client, plan kubescapeReplayPlan) error {
	request := j.Record.Request
	if j.Record.Pending != "" || len(j.Record.Assets) != len(kubescapeReplayRoles)-1 {
		return errKubescapeReplayJournal
	}
	if err := c.verifyStorageMigrationRelease(ctx, request.PlatformDigest); err != nil {
		return err
	}
	archive, err := c.readKubescapeQualifiedArchive(ctx, time.Now().UTC())
	if err != nil || archive != j.Record.Archive {
		return errors.Join(err, errKubescapeReplayPreflight)
	}
	runtime, err := captureNativeRestoreVelero(ctx, c, request.Source)
	if err != nil || runtime != j.Record.Runtime {
		return errors.Join(err, errKubescapeReplayPreflight)
	}
	if err := verifyActualBudgetRestoreClass(ctx, c); err != nil {
		return err
	}
	activation := temporaryV2Activation{c: c, source: request.Source, owner: request.Run, pools: c.inventoryPools}
	size := text(plan.Assets.Restore.claim, "spec", "resources", "requests", "storage")
	storage, err := activation.recoveryClaimStorage(ctx, size)
	if err != nil || !recoveryJSONEqual(storage, j.Record.Storage) {
		return errors.Join(err, errKubescapeReplayPreflight)
	}
	assets := kubescapeReplayAssetList(plan.Assets, j.Record.asset("policy").UID)
	for i, id := range j.Record.Assets {
		asset := assets[i]
		current, err := c.get(ctx, asset.resource, id.Namespace, id.Name, false)
		if err != nil || !kubescapeReplayAssetMatches(current, asset, id, request.Run) {
			return errors.Join(err, errKubescapeReplayJournal)
		}
	}
	if err := c.verifyStorageMigrationRelease(ctx, request.PlatformDigest); err != nil {
		return err
	}
	return j.proveAdmission(ctx, c, plan)
}
