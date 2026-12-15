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
	if operation == restoreHistoricalRootOperation && strings.TrimSpace(getenv("HCLOUD_TOKEN")) == "" {
		return zero, errors.New("the historical root restore requires the provider read credential for admission")
	}
	return historicalRootArchiveInput{Run: run, Source: source, Artifact: artifact}, nil
}

func runHistoricalRootArchive(ctx context.Context, c client, run, source string, input historicalRootArchiveInput) error {
	if c.context != "admin@prod" || !validFleetDMAppliedDigest(input.Artifact) {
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
	a, intent, err := readHistoricalRootStageAllocation(ctx, c, run, source, proof)
	if err != nil {
		return err
	}
	destination, recorded, err := readRecordedHistoricalRootStage(ctx, c, a, intent, proof)
	if err != nil {
		return err
	}
	if !recorded {
		destination, err = stageHistoricalRoot(ctx, c, a, run, source, intent, proof, bind)
		if err != nil {
			return err
		}
	}
	if err := destination.finishStage(ctx, c, source); err != nil {
		return err
	}
	fmt.Printf("HISTORICAL_ROOT_ARCHIVE=STAGED engine=v2 attachment=DETACHED run=%s binding_sha256=%s\n", run, proof.Binding)
	return nil
}

func readRecordedHistoricalRootStage(ctx context.Context, c client, a releasedV1ArchiveAssets, intent object,
	proof historicalRootArchiveProof,
) (historicalRootDestination, bool, error) {
	var zero historicalRootDestination
	if intent == nil {
		return zero, false, nil
	}
	staged, err := c.get(ctx, "configmap", a.scope(), historicalRootStagedName, true)
	if err != nil || staged == nil {
		return zero, false, err
	}
	destination, err := bindHistoricalRootStagedDestination(a, proof, benchmarkIdentity(intent), staged)
	return destination, true, err
}

func stageHistoricalRoot(ctx context.Context, c client, a releasedV1ArchiveAssets, run, source string, intent object,
	proof historicalRootArchiveProof, bind func(context.Context) (historicalRootTargets, error),
) (historicalRootDestination, error) {
	var zero historicalRootDestination
	connection, err := openInventoryTalosClient(ctx)
	if err != nil {
		return zero, errHistoricalRootStage
	}
	destination, stageErr := c.allocateHistoricalRootArchive(ctx, a, run, source, proof, intent)
	if stageErr == nil {
		stageErr = destination.stage(ctx, c, proof, bind, connection.MachineClient)
	}
	if closeErr := connection.Close(); stageErr != nil || closeErr != nil {
		return zero, errors.Join(stageErr, errHistoricalRootStage)
	}
	if err := destination.recordStaged(ctx, c, source, proof); err != nil {
		return zero, err
	}
	return destination, nil
}

func (d historicalRootDestination) finishStage(ctx context.Context, c client, source string) error {
	a := d.Assets
	if err := c.verifyReleasedArchiveNamespace(ctx, a, d.Namespace); err != nil {
		return err
	}
	pod, err := c.get(ctx, "pod", a.scope(), d.Pod.Name, true)
	if err != nil {
		return err
	}
	if pod != nil {
		if benchmarkIdentity(pod) != d.Pod || c.verifyReleasedArchivePods(ctx, a, d.Pod) != nil {
			return errHistoricalRootStage
		}
		if err := c.removeReleasedV1ArchivePod(ctx, a, source, d.Pod); err != nil {
			return err
		}
	}
	return waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		if err := sourceCurrent(ctx, c.run, source); err != nil {
			return errors.Join(errReadinessTerminal, err)
		}
		if err := d.detached(ctx, c); err != nil {
			return err
		}
		if err := sourceCurrent(ctx, c.run, source); err != nil {
			return errors.Join(errReadinessTerminal, err)
		}
		return nil
	})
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

func (d historicalRootDestination) recordStaged(ctx context.Context, c client, source string, proof historicalRootArchiveProof) error {
	if _, err := d.observe(ctx, c, proof); err != nil {
		return err
	}
	desired := d.stagedRecord(proof)
	created, writeErr := c.create(ctx, source, desired)
	seen, err := c.get(ctx, "configmap", d.Assets.scope(), historicalRootStagedName, false)
	if err != nil || !matchHistoricalRootStageRecord(seen, desired) ||
		created != nil && benchmarkIdentity(seen) != benchmarkIdentity(created) {
		return errors.Join(err, writeErr, errHistoricalRootStage)
	}
	return nil
}
