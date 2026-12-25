package main

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/devantler-tech/platform/internal/strictjson"
)

type openBaoStageRetirement struct {
	archived, serving openBaoPairRecord
	destinations      [2]openBaoStorageRebind
}

func bindSupersededOpenBaoJournals(items []object, member, earlierRun string) (openBaoStageRetirement, error) {
	var zero openBaoStageRetirement
	if !knownOpenBaoMember(member) || !recoveryRun.MatchString(earlierRun) {
		return zero, errOpenBaoProviderStorage
	}
	active := openBaoPairJournalName(member)
	archive := active + "-attempt-"
	var prior, serving openBaoPairRecord
	var history []openBaoPairRecord
	seen := map[string]bool{}
	for _, item := range items {
		name := text(item, "metadata", "name")
		if name != active && !strings.HasPrefix(name, archive) {
			continue
		}
		uid := text(item, "metadata", "uid")
		payload := []byte(text(item, "data", "record"))
		var record openBaoPairRecord
		if !recoveredNativeObject(item, "v1", "ConfigMap", openBaoPairJournalNamespace) || seen[uid] ||
			strictjson.Validate(payload, nil) != nil || json.Unmarshal(payload, &record) != nil ||
			!record.valid() || record.Plan.Input.Member != member ||
			text(item, "metadata", "annotations", openBaoCopyFenceOwner) != record.Plan.Run+":"+record.Plan.Source {
			return zero, errOpenBaoProviderStorage
		}
		seen[uid] = true
		switch name {
		case active:
			if serving != (openBaoPairRecord{}) {
				return zero, errOpenBaoProviderStorage
			}
			serving = record
		case archive + record.Plan.Run:
			if record.Plan.Run == earlierRun {
				prior = record
			}
		default:
			return zero, errOpenBaoProviderStorage
		}
		history = append(history, record)
	}
	destinations, err := bindSupersededOpenBaoStage(prior, serving, history)
	if err != nil {
		return zero, err
	}
	return openBaoStageRetirement{archived: prior, serving: serving, destinations: destinations}, nil
}

// bindSupersededOpenBaoStage identifies the staging pair from a rolled-back
// attempt after a different pair has taken over the same original member.
// The caller still needs native custody, attachment and admission checks.
func bindSupersededOpenBaoStage(prior, serving openBaoPairRecord, history []openBaoPairRecord) ([2]openBaoStorageRebind, error) {
	var zero [2]openBaoStorageRebind
	if !prior.valid() || !serving.valid() || prior.Plan.Run == serving.Plan.Run ||
		!prior.RolledBack || prior.Phase != openBaoPairStaged || prior.Plan.StagingRun != "" ||
		serving.RolledBack || serving.Phase != openBaoPairReady ||
		!sameOpenBaoRetainedStorage(prior.Plan.Original, serving.Plan.Original) {
		return zero, errOpenBaoProviderStorage
	}

	seen := make(map[string]bool, len(history))
	foundPrior, foundServing := false, false
	for _, entry := range history {
		if !entry.valid() || entry.Plan.Input.Member != serving.Plan.Input.Member || seen[entry.Plan.Run] {
			return zero, errOpenBaoProviderStorage
		}
		seen[entry.Plan.Run] = true
		if entry == prior {
			foundPrior = true
			continue
		}
		foundServing = foundServing || entry == serving

		// A later attempt can record reuse before it records destinations.
		// Check both the staging grant and the object identities.
		owner, _ := entry.Plan.stagingOwner()
		if owner == prior.Plan.Run || overlapsOpenBaoDestinations(prior.Destinations, entry.Destinations) {
			return zero, errOpenBaoProviderStorage
		}
	}
	if !foundPrior || !foundServing {
		return zero, errOpenBaoProviderStorage
	}
	return prior.Destinations, nil
}

func overlapsOpenBaoDestinations(prior, other [2]openBaoStorageRebind) bool {
	for _, old := range prior {
		for _, candidate := range other {
			if old.StagingClaim.Name == candidate.StagingClaim.Name || old.StagingClaim.UID == candidate.StagingClaim.UID ||
				old.DestinationPV.Name == candidate.DestinationPV.Name || old.DestinationPV.UID == candidate.DestinationPV.UID ||
				old.DestinationVolume.Name == candidate.DestinationVolume.Name ||
				old.DestinationVolume.UID == candidate.DestinationVolume.UID {
				return true
			}
		}
	}
	return false
}

// Verify the replacement and its retained provider originals before handing
// the read-only storage observation to the selected stage's native checks.
func readOpenBaoStageCustody(ctx context.Context, c client, member, earlierRun, token string,
	disks []cnpgRecoveryDiskBinding) (openBaoStageRetirement, openBaoCopyStorage, error) {
	var zero openBaoStageRetirement
	var noStorage openBaoCopyStorage
	history, err := c.list(ctx, "configmaps", openBaoPairJournalNamespace)
	if err != nil {
		return zero, noStorage, err
	}
	selection, err := bindSupersededOpenBaoJournals(history, member, earlierRun)
	if err != nil {
		return zero, noStorage, err
	}
	if err := verifyInterruptedOpenBaoAttempt(ctx, c, selection.archived.Plan.Run, selection.archived.Plan.Source); err != nil {
		return zero, noStorage, err
	}
	journal := openBaoPairJournal{client: c, record: selection.serving}
	replacement, err := journal.readServingV2Pair(ctx, token, disks)
	if err != nil || replacement != selection.serving.Replacement {
		return zero, noStorage, errOpenBaoProviderStorage
	}
	storage, err := journal.readCopyStorage(ctx, token, 3, true)
	if err != nil {
		return zero, noStorage, err
	}
	if benchmarkIdentity(uniqueOpenBaoObject(storage.pods, member)) != replacement {
		return zero, noStorage, errOpenBaoProviderStorage
	}
	return selection, storage, nil
}

func rebindOpenBaoStageCustody(ctx context.Context, c client, member, earlierRun string, selection openBaoStageRetirement) error {
	latest, err := c.list(ctx, "configmaps", openBaoPairJournalNamespace)
	if err != nil {
		return err
	}
	current, err := bindSupersededOpenBaoJournals(latest, member, earlierRun)
	if err != nil || current != selection {
		return errOpenBaoProviderStorage
	}
	return nil
}

func readBoundOpenBaoRetirementAssets(ctx context.Context, c client, selection openBaoStageRetirement,
	storage openBaoCopyStorage) ([2]nativeRestoreDetachedObservation, error) {
	var assets [2]nativeRestoreDetachedObservation
	claims, err := c.list(ctx, "persistentvolumeclaims", "*")
	if err != nil {
		return assets, err
	}
	desired := openBaoStagingClaims(selection.archived.Plan.stagingOwner())
	for index, target := range selection.destinations {
		asset, err := readBoundOpenBaoRetirementAsset(ctx, c, target, storage, claims, desired[index], false)
		if err != nil {
			return [2]nativeRestoreDetachedObservation{}, err
		}
		assets[index] = asset
	}
	return assets, nil
}

func readBoundOpenBaoRetirementAsset(ctx context.Context, c client, target openBaoStorageRebind,
	storage openBaoCopyStorage, claims []object, desired object, reclaimRequested bool) (nativeRestoreDetachedObservation, error) {
	var zero nativeRestoreDetachedObservation
	fullClaim := onlyRetainedCSIClaim(target.StagingClaim, target.DestinationPV, target.DestinationVolume, storage.pvs, claims)
	if fullClaim == nil {
		return zero, errOpenBaoProviderStorage
	}
	if err := verifyOpenBaoDestinationSetDetached(ctx, c, []openBaoStorageRebind{target}); err != nil {
		return zero, err
	}
	pv := uniqueOpenBaoObject(storage.pvs, target.DestinationPV.Name)
	if reclaimRequested && text(pv, "spec", "persistentVolumeReclaimPolicy") == "Delete" {
		normalized := maps.Clone(pv)
		spec := maps.Clone(valueObject(pv, "spec"))
		spec["persistentVolumeReclaimPolicy"] = "Retain"
		normalized["spec"] = spec
		storage.pvs = slices.Clone(storage.pvs)
		for index, candidate := range storage.pvs {
			if benchmarkIdentity(candidate) == target.DestinationPV {
				storage.pvs[index] = normalized
			}
		}
	}
	claim, err := storage.claimForRelease(target.StagingClaim, target.DestinationPV, "longhorn-v2", "driver.longhorn.io",
		target.DestinationVolume.Name, target.Source.Bytes)
	if err != nil || !matchOpenBaoStagedClaim(claim, desired) {
		return zero, errOpenBaoProviderStorage
	}
	if text(fullClaim, "metadata", "resourceVersion") != text(claim, "metadata", "resourceVersion") {
		return zero, errOpenBaoProviderStorage
	}
	return nativeRestoreDetachedObservation{Claim: claim, PV: pv}, nil
}

func onlyRetainedCSIClaim(claimID, pvID, backendID benchmarkResource, pvs, claims []object) object {
	pvFound := false
	for _, pv := range pvs {
		ref := valueObject(valueObject(pv, "spec"), "claimRef")
		hasBackend := text(pv, "spec", "csi", "volumeHandle") == backendID.Name
		hasClaimUID := text(ref, "uid") == claimID.UID
		hasClaimName := text(ref, "namespace") == claimID.Namespace && text(ref, "name") == claimID.Name
		if benchmarkIdentity(pv) == pvID {
			if pvFound || !hasBackend || !hasClaimUID || !hasClaimName {
				return nil
			}
			pvFound = true
			continue
		}
		if hasBackend || hasClaimUID || hasClaimName {
			return nil
		}
	}
	if !pvFound {
		return nil
	}
	var bound object
	for _, claim := range claims {
		if text(claim, "spec", "volumeName") != pvID.Name {
			continue
		}
		if bound != nil || benchmarkIdentity(claim) != claimID {
			return nil
		}
		bound = claim
	}
	return bound
}
