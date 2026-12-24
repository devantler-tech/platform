package main

import (
	"context"
	"errors"
	"maps"
	"os"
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
	err = journal.installRemaining(ctx, c, plan)
	return journal, err
}

func (j *kubescapeReplayJournal) installRemaining(ctx context.Context, c client, plan kubescapeReplayPlan) error {
	if j.Record.Pending != "" {
		return errKubescapeReplayJournal
	}
	for _, role := range kubescapeReplayRoles[len(j.Record.Assets):] {
		if err := j.qualifyNextKubescapeAsset(ctx, c, plan, role); err != nil {
			return err
		}
		if err := j.createAsset(ctx, c, plan.Assets, role); err != nil {
			return err
		}
	}
	return nil
}

func (j kubescapeReplayJournal) qualifyNextKubescapeAsset(ctx context.Context, c client, plan kubescapeReplayPlan, role string) error {
	// Prove admission before allocating scratch resources and again before
	// Velero creates any pods in the isolated namespace.
	switch role {
	case "claim":
		return j.proveAdmission(ctx, c, plan)
	case "restore":
		return j.verifyRestoreAdmission(ctx, c, plan)
	default:
		return nil
	}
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
	return j.createPendingKubescapeAsset(ctx, c, asset, role)
}

func (j *kubescapeReplayJournal) createPendingKubescapeAsset(ctx context.Context, c client, asset kubescapeReplayAsset, role string) error {
	if j.Record.Pending != role {
		return errKubescapeReplayJournal
	}
	executor, err := j.execution()
	if err != nil {
		return err
	}
	name, namespace := text(asset.manifest, "metadata", "name"), text(asset.manifest, "metadata", "namespace")
	created, err := c.create(ctx, executor.Source, asset.manifest)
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
	executor, err := j.execution()
	if err != nil {
		return err
	}
	originalRun := ""
	if j.Record.Recovery != nil {
		originalRun = request.Run
	}
	receipt := benchmarkFenceReceipt{PolicyUID: j.Record.asset("policy").UID, BindingUID: j.Record.asset("binding").UID}
	return proveKubescapeReplayAdmission(ctx, c, request.Run, executor.Source, originalRun, plan, receipt)
}

func (j kubescapeReplayJournal) verifyRestoreAdmission(ctx context.Context, c client, plan kubescapeReplayPlan) error {
	if (j.Record.Pending != "" && j.Record.Pending != "restore") || len(j.Record.Assets) != len(kubescapeReplayRoles)-1 {
		return errKubescapeReplayJournal
	}
	executor, err := j.execution()
	if err != nil {
		return err
	}
	if err := c.verifyStorageMigrationRelease(ctx, executor.PlatformDigest); err != nil {
		return err
	}
	if err := c.verifyKubescapeReplayArchive(ctx, j.Record.Archive); err != nil {
		return errors.Join(err, errKubescapeReplayPreflight)
	}
	runtime, err := captureNativeRestoreVelero(ctx, c, executor.Source)
	if err != nil || runtime != j.Record.Runtime {
		return errors.Join(err, errKubescapeReplayPreflight)
	}
	if err := verifyActualBudgetRestoreClass(ctx, c); err != nil {
		return err
	}
	activation := temporaryV2Activation{c: c, source: executor.Source, owner: executor.Run, pools: c.inventoryPools}
	size := text(plan.Assets.Restore.claim, "spec", "resources", "requests", "storage")
	storage, err := activation.recoveryClaimStorage(ctx, size)
	if err != nil || !recoveryJSONEqual(storage, j.Record.Storage) {
		return errors.Join(err, errKubescapeReplayPreflight)
	}
	if err := j.verifyInstalledKubescapeAssets(ctx, c, plan.Assets, false); err != nil {
		return err
	}
	if err := c.verifyStorageMigrationRelease(ctx, executor.PlatformDigest); err != nil {
		return err
	}
	return j.proveAdmission(ctx, c, plan)
}

func (j kubescapeReplayJournal) verifyInstalledKubescapeAssets(ctx context.Context, c client, plan kubescapeReplayAssets, adoptingRestore bool) error {
	assets := kubescapeReplayAssetList(plan, j.Record.asset("policy").UID)
	for i, id := range j.Record.Assets {
		asset := assets[i]
		current, err := c.get(ctx, asset.resource, id.Namespace, id.Name, false)
		if err != nil {
			return errors.Join(err, errKubescapeReplayJournal)
		}
		if kubescapeReplayAssetMatches(current, asset, id, j.Record.Request.Run) {
			continue
		}
		if !adoptingRestore || kubescapeReplayRoles[i] != "claim" {
			return errKubescapeReplayJournal
		}
		if err := j.verifyKubescapeResumeBoundClaim(ctx, c, asset, current, id); err != nil {
			return err
		}
	}
	return nil
}

func (j kubescapeReplayJournal) verifyKubescapeResumeBoundClaim(ctx context.Context, c client, asset kubescapeReplayAsset, claim object, id benchmarkResource) error {
	pvName := "pvc-" + id.UID
	if text(claim, "status", "phase") != "Bound" || text(claim, "spec", "volumeName") != pvName {
		return errKubescapeReplayJournal
	}
	// The binder adds volumeName to the original claim. Compare every other
	// field normally, then verify the unchanged live claim and its backend.
	spec := maps.Clone(valueObject(claim, "spec"))
	delete(spec, "volumeName")
	unbound := maps.Clone(claim)
	unbound["spec"] = spec
	run := j.Record.Request.Run
	if !kubescapeReplayAssetMatches(unbound, asset, id, run) {
		return errKubescapeReplayJournal
	}
	pv, err := c.get(ctx, "persistentvolume", "", pvName, false)
	if err != nil {
		return errors.Join(err, errKubescapeReplayJournal)
	}
	volume, err := c.get(ctx, "volumes.longhorn.io", "longhorn-system", pvName, false)
	if err != nil || !filesystemReplayAllocationMatches(run, id.Namespace, kubescapeReplayClaim, kubescapeReplayOwner,
		claim, pv, volume, asset.manifest, "Retain") {
		return errors.Join(err, errKubescapeReplayJournal)
	}
	return nil
}
