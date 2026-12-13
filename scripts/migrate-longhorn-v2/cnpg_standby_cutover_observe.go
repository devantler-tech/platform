package main

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
)

const umamiStandbyObservationOperation = "observe-umami-v2-standby"

func authorizeUmamiStandbyObservation(getenv func(string) string) (string, string, error) {
	return authorizeUmamiStandbyTarget(getenv, umamiStandbyObservationOperation)
}

func authorizeUmamiStandbyTarget(getenv func(string) string, operation string) (string, string, error) {
	return authorizeCNPGStandbyTarget(getenv, operation, "umami-db")
}

func authorizeCNPGStandbyTarget(getenv func(string) string, operation, database string) (string, string, error) {
	if getenv("LONGHORN_V2_OPERATION") != operation || getenv("LONGHORN_V2_DATABASE") != database ||
		getenv("LONGHORN_V2_NODE") != "" {
		return "", "", errors.New("the exact database standby observation is required")
	}
	confirmation := getenv("LONGHORN_V2_CONFIRM")
	items := strings.Split(confirmation, ":")
	if len(items) != 3 || items[0] != operation || items[1] == items[2] {
		return "", "", errors.New("the original and spare standby must be specified and distinct")
	}
	for _, name := range items[1:] {
		if _, err := cnpgInstanceID(name, database); err != nil {
			return "", "", err
		}
	}
	if err := authorizeWorkflow(getenv, confirmation); err != nil {
		return "", "", err
	}
	return items[1], items[2], nil
}

func observeUmamiStandbyCutover(ctx context.Context, c client, source, target, spare string) (cnpgStandbyCutover, error) {
	return observeCNPGStandbyCutover(ctx, c, source, cnpgSource{Namespace: "umami", Name: "umami-db"}, target, spare)
}

func observeCNPGStandbyCutover(ctx context.Context, c client, source string, database cnpgSource, target, spare string) (cnpgStandbyCutover, error) {
	name, namespace := database.Name, database.Namespace
	if _, err := cnpgInstanceID(target, name); err != nil {
		return cnpgStandbyCutover{}, err
	}
	if _, err := cnpgInstanceID(spare, name); err != nil || spare == target {
		return cnpgStandbyCutover{}, errors.New("the selected standby and spare must be distinct database instances")
	}
	before, err := observeCNPGMigration(ctx, c, name, source)
	if err != nil {
		return cnpgStandbyCutover{}, err
	}
	activation := temporaryV2Activation{c: c, source: source, owner: os.Getenv("GITHUB_RUN_ID"), pools: c.inventoryPools}
	qualified, err := activation.rebindCNPGStandbyArchiveStorage(ctx, database, before, true, nil)
	if err != nil {
		return cnpgStandbyCutover{}, err
	}
	spareBefore, err := readCNPGV2Standby(ctx, c, before, spare, qualified.Disks)
	if err != nil {
		return cnpgStandbyCutover{}, err
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", namespace, target, false)
	if err != nil {
		return cnpgStandbyCutover{}, err
	}
	pvName := "pvc-" + text(claim, "metadata", "uid")
	if !nativeRestoreUID(text(claim, "metadata", "uid")) || text(claim, "spec", "volumeName") != pvName {
		return cnpgStandbyCutover{}, errors.New("the selected standby has no original bound storage identity")
	}
	pv, err := c.get(ctx, "persistentvolume", "", pvName, false)
	if err != nil {
		return cnpgStandbyCutover{}, err
	}
	budget, err := c.get(ctx, "poddisruptionbudget", namespace, name, false)
	if err != nil {
		return cnpgStandbyCutover{}, err
	}
	pods, err := c.list(ctx, "pods", namespace)
	if err != nil {
		return cnpgStandbyCutover{}, err
	}
	after, err := observeCNPGMigration(ctx, c, name, source)
	if err != nil {
		return cnpgStandbyCutover{}, err
	}
	if err := validateCNPGObservation(before, after); err != nil {
		return cnpgStandbyCutover{}, err
	}
	spareAfter, err := readCNPGV2Standby(ctx, c, after, spare, qualified.Disks)
	if err != nil || !reflect.DeepEqual(spareBefore, spareAfter) {
		return cnpgStandbyCutover{}, errors.New("the qualified V2 spare changed during observation")
	}
	var volume object
	var provider *providerCNPGOriginal
	if providerCNPGStandbySource(database.Name) == database {
		original, err := readAttachedProviderCNPGOriginal(ctx, c, cnpgRecoveryPodByName(pods, target), claim, pv)
		if err != nil {
			return cnpgStandbyCutover{}, err
		}
		provider = &original
	} else {
		volume, err = c.get(ctx, "volumes.longhorn.io", "longhorn-system", pvName, false)
		if err != nil {
			return cnpgStandbyCutover{}, err
		}
	}
	result, err := bindCNPGStandbyCutover(after, pods, target, claim, pv, volume, budget, provider)
	if err != nil {
		return cnpgStandbyCutover{}, err
	}
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return cnpgStandbyCutover{}, err
	}
	result.Spare = spareAfter
	result.StreamingRecovery = qualified.streamingRecovery
	return result, nil
}

func (a temporaryV2Activation) rebindCNPGStandbyArchiveStorage(ctx context.Context, database cnpgSource, observation cnpgObservation,
	needsCapacity bool, expected *cnpgRecordedStreamingRecovery,
) (cnpgStorageEnvironment, error) {
	if database.Name != "" && cnpgStreamingRecoveryDatabaseSource(database.Name) == database {
		return a.rebindCNPGStreamingCutoverStorage(ctx, database, observation, needsCapacity, expected)
	}
	c := a.c
	refused := errors.New("the completed V2 backup recovery for this database is unverified")
	if expected != nil || !knownCNPGArchiveSource(database.Namespace, database.Name) ||
		text(observation.Cluster, "metadata", "namespace") != database.Namespace ||
		text(observation.Cluster, "metadata", "name") != database.Name {
		return cnpgStorageEnvironment{}, refused
	}
	_, proof, err := readCNPGProof(ctx, c, database.Name)
	primary := observation.States[text(observation.Cluster, "status", "currentPrimary")]
	if err != nil || proof.Phase != cnpgArchiveCredentialRetired || !proof.RestoreVerified || validateCNPGRestoreReceipt(proof) != nil ||
		proof.Plan.Source.Namespace != database.Namespace || proof.Plan.Source.Cluster != database.Name ||
		proof.Plan.Source.ClusterUID != text(observation.Cluster, "metadata", "uid") ||
		proof.Plan.Barrier.SystemID != primary.SystemID {
		return cnpgStorageEnvironment{}, refused
	}
	run, source := proof.Run, proof.Source
	if proof.Executor != nil {
		run, source = proof.Executor.Run, proof.Executor.Source
	}
	result, err := readFinishedMigrationRun(ctx, c, run, source)
	if err != nil || result.Attempt != 1 || result.Conclusion != "success" {
		return cnpgStorageEnvironment{}, refused
	}
	var size *string
	if needsCapacity {
		size = &proof.Plan.Source.Size
	}
	qualified, err := a.observeRecoveryStorage(ctx, size)
	if err != nil || proof.Storage == nil || !recoveryStoragePreservesArchive(qualified, *proof.Storage) {
		return cnpgStorageEnvironment{}, errors.New("the raw storage qualified during backup recovery is unverified")
	}
	// Independently verify that the same restored V2 copy still exists. A
	// completed run alone cannot prove that backup retention still applies.
	if _, err := readRecoveredStorageSnapshot(ctx, c, proof, &qualified); err != nil {
		return cnpgStorageEnvironment{}, errors.New("the retained database archive copy is unverified on the qualified disks")
	}
	return qualified, nil
}
