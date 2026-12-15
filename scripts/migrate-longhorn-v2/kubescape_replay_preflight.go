package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

var errKubescapeReplayPreflight = errors.New("Kubescape recovery inputs or protected storage admission are unverified")

const kubescapeVerifierRepository = "ghcr.io/" + kubescapeVerifierPackage + "@"

// The protected runner verifies the published index's signature and resolves
// its exact Linux amd64 child before supplying these two digests.
type kubescapeVerifierRelease struct {
	Source, Index, Manifest string
}

type kubescapeReplayRequest struct {
	Run, Source, PlatformDigest, Confirmation string
	Verifier                                  kubescapeVerifierRelease
	BeforeID, AfterID                         benchmarkResource
	Before, After                             kubescapeWitnessCapture
}

type kubescapeReplayPlan struct {
	Archive               kubescapeQualifiedArchive
	Assets                kubescapeReplayAssets
	Runtime               nativeRestoreVeleroEpoch
	Storage               cnpgStorageEnvironment
	Executor              string
	VerifierManifestImage string
}

func (r kubescapeReplayRequest) verifiedConfirmation(archive kubescapeQualifiedArchive) (string, error) {
	if !validFleetDMAppliedDigest(r.PlatformDigest) || !validFleetDMAppliedDigest(r.Verifier.Index) ||
		!validFleetDMAppliedDigest(r.Verifier.Manifest) || !benchmarkSourcePattern.MatchString(r.Verifier.Source) ||
		!benchmarkSourcePattern.MatchString(r.Source) || kubescapeWitnessRun(r.BeforeID) == "" ||
		kubescapeWitnessRun(r.AfterID) == "" || r.BeforeID.Name == r.AfterID.Name || r.BeforeID.UID == r.AfterID.UID {
		return "", errKubescapeReplayPreflight
	}
	if _, err := bindKubescapeArchiveWitness(archive, r.Before, r.After); err != nil {
		return "", err
	}
	bound := struct {
		Source, PlatformDigest string
		Verifier               kubescapeVerifierRelease
		Archive                kubescapeQualifiedArchive
		BeforeID, AfterID      benchmarkResource
		Before, After          kubescapeWitnessCapture
	}{r.Source, r.PlatformDigest, r.Verifier, archive, r.BeforeID, r.AfterID, r.Before, r.After}
	b, err := json.Marshal(bound)
	if err != nil {
		return "", errKubescapeReplayPreflight
	}
	return fmt.Sprintf("%x", sha256.Sum256(b)), nil
}

// prepareKubescapeReplay qualifies the reviewed production release, current
// archive, protected identity and exact scratch size without creating resources.
func prepareKubescapeReplay(ctx context.Context, c client, request kubescapeReplayRequest) (kubescapeReplayPlan, error) {
	var zero kubescapeReplayPlan
	if c.context != "admin@prod" || !validBenchmarkOwner(request.Run, request.Source) ||
		!retentionDigest.MatchString(request.Confirmation) || sourceCurrent(ctx, c.run, request.Source) != nil {
		return zero, errKubescapeReplayPreflight
	}
	if err := c.verifyStorageMigrationRelease(ctx, request.PlatformDigest); err != nil {
		return zero, err
	}
	pair, err := c.readKubescapeWitnessPair(ctx, kubescapeWitnessRun(request.AfterID))
	if err != nil || pair.BeforeID != request.BeforeID || pair.AfterID != request.AfterID ||
		!recoveryJSONEqual(pair.Before.Capture, request.Before) || !recoveryJSONEqual(pair.After.Capture, request.After) {
		return zero, errKubescapeReplayPreflight
	}
	archive := pair.After.Archive
	confirmation, err := request.verifiedConfirmation(archive)
	if err != nil || confirmation != request.Confirmation {
		return zero, errKubescapeReplayPreflight
	}
	velero, err := captureNativeRestoreVelero(ctx, c, request.Source)
	if err != nil {
		return zero, err
	}
	executor, err := corootKeeperFenceUser(ctx, c)
	if err != nil {
		return zero, err
	}
	helper := "docker.io/velero/velero@sha256:" + velero.Digest
	verifier := kubescapeVerifierRepository + request.Verifier.Index
	assets, err := prepareKubescapeArchiveReplay(request.Run, archive, request.Before, request.After, helper, verifier, executor)
	if err != nil {
		return zero, err
	}
	if err := verifyActualBudgetRestoreClass(ctx, c); err != nil {
		return zero, err
	}
	if err := c.verifyKubescapeReplayScopeClear(ctx); err != nil {
		return zero, err
	}
	activation := temporaryV2Activation{c: c, source: request.Source, owner: request.Run, pools: c.inventoryPools}
	storage, err := activation.recoveryClaimStorage(ctx, text(assets.Restore.claim, "spec", "resources", "requests", "storage"))
	if err != nil {
		return zero, err
	}
	if err := c.verifyKubescapeReplayArchive(ctx, archive); err != nil || sourceCurrent(ctx, c.run, request.Source) != nil {
		return zero, errKubescapeReplayPreflight
	}
	if err := c.verifyStorageMigrationRelease(ctx, request.PlatformDigest); err != nil {
		return zero, err
	}
	return kubescapeReplayPlan{
		Archive: archive, Runtime: velero, Assets: assets, Storage: storage, Executor: executor,
		VerifierManifestImage: kubescapeVerifierRepository + request.Verifier.Manifest,
	}, nil
}

func (c client) verifyKubescapeReplayScopeClear(ctx context.Context) error {
	if err := c.verifyReplayScopeClear(ctx, kubescapeReplayPrefix, kubescapeReplayOwner); err != nil {
		return err
	}
	for _, scope := range [...]struct {
		resource, api, kind, namespace string
	}{
		{"configmaps", "v1", "ConfigMap", "velero"},
		{"configmaps", "v1", "ConfigMap", kubescapeReplayJournalNamespace},
		{"validatingadmissionpolicies.admissionregistration.k8s.io", benchmarkAdmissionAPI, "ValidatingAdmissionPolicy", ""},
		{"validatingadmissionpolicybindings.admissionregistration.k8s.io", benchmarkAdmissionAPI, "ValidatingAdmissionPolicyBinding", ""},
	} {
		items, err := c.list(ctx, scope.resource, scope.namespace)
		if err != nil || items == nil || !recoveredStorageInventory(items, scope.api, scope.kind, scope.namespace) {
			return errKubescapeReplayPreflight
		}
		for _, item := range items {
			if scope.namespace == kubescapeReplayJournalNamespace && strings.HasPrefix(text(item, "metadata", "name"), kubescapeReplayJournalPrefix) &&
				isRetiredKubescapeReplayJournal(item) {
				continue
			}
			if strings.HasPrefix(text(item, "metadata", "name"), kubescapeReplayPrefix) ||
				strings.HasPrefix(text(item, "metadata", "name"), kubescapeReplayJournalPrefix) ||
				text(item, "metadata", "labels", kubescapeReplayOwner) != "" ||
				strings.HasPrefix(text(item, "spec", "policyName"), kubescapeReplayPrefix) {
				return errKubescapeReplayPreflight
			}
		}
	}
	return nil
}
