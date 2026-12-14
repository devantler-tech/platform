package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/devantler-tech/platform/internal/namespaceinventory"
)

const (
	stageHistoricalRootOperation  = "stage-longhorn-v1-root-snapshot"
	historicalRootArchiveWorkflow = namespaceinventory.HistoricalRootArchiveWorkflow
	historicalRootStagedName      = "historical-root-staged"
)

type historicalRootArchiveInput struct {
	Run, Source, Artifact string
}

func authorizeHistoricalRootArchive(getenv func(string) string, operation string) (historicalRootArchiveInput, error) {
	var zero historicalRootArchiveInput
	confirm := getenv("LONGHORN_V2_CONFIRM")
	scope, ok := strings.CutPrefix(confirm, operation+":")
	run, source, separated := strings.Cut(scope, ":")
	artifact := getenv("LONGHORN_HISTORICAL_ROOT_ARTIFACT")
	if (operation != stageHistoricalRootOperation && operation != publishHistoricalRootOperation &&
		operation != backupHistoricalRootOperation && operation != restoreHistoricalRootOperation) ||
		!ok || !separated || !validBenchmarkOwner(run, source) || run == getenv("GITHUB_RUN_ID") ||
		!validFleetDMAppliedDigest(artifact) || getenv("LONGHORN_V2_OPERATION") != operation ||
		getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" {
		return zero, errHistoricalRootStage
	}
	if err := authorizeWorkflowRef(getenv, confirm, historicalRootArchiveWorkflow); err != nil {
		return zero, err
	}
	return historicalRootArchiveInput{Run: run, Source: source, Artifact: artifact}, nil
}

func runHistoricalRootArchive(ctx context.Context, c client, run, source string, input historicalRootArchiveInput) error {
	if c.context != "admin@prod" || !validFleetDMAppliedDigest(input.Artifact) {
		return errHistoricalRootStage
	}
	a, err := newReleasedV1ArchiveAssets(run, source, historicalRootArchiveWorker, historicalRootArchiveCapacity)
	if err != nil {
		return errHistoricalRootStage
	}
	ctx, cancel := context.WithTimeout(ctx, 22*time.Minute)
	defer cancel()
	proof, err := readHistoricalRootArchiveProof(ctx, c, source, input.Run, input.Source)
	if err != nil {
		return err
	}
	bind := func(ctx context.Context) (historicalRootTargets, error) {
		if sourceCurrent(ctx, c.run, source) != nil || c.verifyStorageMigrationRelease(ctx, input.Artifact) != nil {
			return historicalRootTargets{}, errHistoricalRootStage
		}
		return c.historicalRootProofTargets(ctx, historicalRootLookup, historicalRootPlan)
	}
	if _, err := bind(ctx); err != nil {
		return err
	}
	connection, err := openInventoryTalosClient(ctx)
	if err != nil {
		return errHistoricalRootStage
	}
	destination, stageErr := c.allocateHistoricalRootArchive(ctx, a, proof)
	if stageErr == nil {
		stageErr = destination.stage(ctx, c, proof, bind, connection.MachineClient)
	}
	if closeErr := connection.Close(); stageErr != nil || closeErr != nil {
		return errors.Join(stageErr, errHistoricalRootStage)
	}
	if err := destination.recordStaged(ctx, c, proof); err != nil {
		return err
	}
	if err := c.removeReleasedV1ArchivePod(ctx, a, source, destination.Pod); err != nil {
		return err
	}
	if err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		return destination.detached(ctx, c)
	}); err != nil {
		return err
	}
	fmt.Printf("HISTORICAL_ROOT_ARCHIVE=STAGED engine=v2 attachment=DETACHED run=%s binding_sha256=%s\n", run, proof.Binding)
	return nil
}

func (d historicalRootDestination) detached(ctx context.Context, c client) error {
	if err := c.verifyReleasedArchiveNamespace(ctx, d.Assets, d.Namespace); err != nil {
		return err
	}
	if err := c.verifyReleasedArchivePods(ctx, d.Assets, benchmarkResource{}); err != nil {
		return err
	}
	return c.verifyDetachedV2Archive(ctx, d.Assets, d.Claim, d.PV, d.V2, historicalRootArchiveBytes)
}

func (d historicalRootDestination) stagedRecord(proof historicalRootArchiveProof) object {
	return object{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": d.Assets.metadata(historicalRootStagedName), "immutable": true,
		"data": object{
			"binding": proof.Binding, "digest": proof.Digest, "intent-uid": d.Intent.UID,
			"namespace-uid": d.Namespace.UID, "policy-uid": d.Policy.UID, "script-uid": d.Script.UID,
			"pod-uid": d.Pod.UID, "claim-uid": d.Claim.UID, "pv-name": d.PV.Name, "pv-uid": d.PV.UID,
			"volume-name": d.V2.Name, "volume-uid": d.V2.UID,
		},
	}
}

func (d historicalRootDestination) recordStaged(ctx context.Context, c client, proof historicalRootArchiveProof) error {
	if _, err := d.observe(ctx, c, proof); err != nil {
		return err
	}
	desired := d.stagedRecord(proof)
	created, writeErr := c.create(ctx, d.Assets.source, desired)
	seen, err := c.get(ctx, "configmap", d.Assets.scope(), historicalRootStagedName, false)
	if err != nil || !matchHistoricalRootStageRecord(seen, desired) ||
		created != nil && benchmarkIdentity(seen) != benchmarkIdentity(created) {
		return errors.Join(err, writeErr, errHistoricalRootStage)
	}
	return nil
}
