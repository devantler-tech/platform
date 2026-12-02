package main

import (
	"context"
	"encoding/json"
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

// Verify the replacement and its retained provider originals first, then
// return the old bound staging assets only while they are fully detached.
func readSupersededOpenBaoStage(ctx context.Context, c client, member, earlierRun, token string,
	disks []cnpgRecoveryDiskBinding) (openBaoStageRetirement, [2]nativeRestoreDetachedObservation, error) {
	var zero openBaoStageRetirement
	var noAssets [2]nativeRestoreDetachedObservation
	history, err := c.list(ctx, "configmaps", openBaoPairJournalNamespace)
	if err != nil {
		return zero, noAssets, err
	}
	selection, err := bindSupersededOpenBaoJournals(history, member, earlierRun)
	if err != nil {
		return zero, noAssets, err
	}
	if err := verifyInterruptedOpenBaoAttempt(ctx, c, selection.archived.Plan.Run, selection.archived.Plan.Source); err != nil {
		return zero, noAssets, err
	}
	journal := openBaoPairJournal{client: c, record: selection.serving}
	replacement, err := journal.readServingV2Pair(ctx, token, disks)
	if err != nil || replacement != selection.serving.Replacement {
		return zero, noAssets, errOpenBaoProviderStorage
	}
	storage, err := journal.readCopyStorage(ctx, token, 3, true)
	if err != nil {
		return zero, noAssets, err
	}
	assets, err := readBoundOpenBaoRetirementAssets(ctx, c, selection, storage)
	if err != nil {
		return zero, noAssets, err
	}
	latest, err := c.list(ctx, "configmaps", openBaoPairJournalNamespace)
	if err != nil {
		return zero, noAssets, err
	}
	current, err := bindSupersededOpenBaoJournals(latest, member, earlierRun)
	if err != nil || current != selection {
		return zero, noAssets, errOpenBaoProviderStorage
	}
	return selection, assets, nil
}

func readBoundOpenBaoRetirementAssets(ctx context.Context, c client, selection openBaoStageRetirement,
	storage openBaoCopyStorage) ([2]nativeRestoreDetachedObservation, error) {
	var assets [2]nativeRestoreDetachedObservation
	if err := verifyOpenBaoDestinationsDetached(ctx, c, selection.destinations); err != nil {
		return assets, err
	}
	claims, err := c.list(ctx, "persistentvolumeclaims", "*")
	if err != nil {
		return assets, err
	}
	desired := openBaoStagingClaims(selection.archived.Plan.stagingOwner())
	for index, target := range selection.destinations {
		if !onlyOpenBaoRetirementBinding(target, storage.pvs, claims) {
			return [2]nativeRestoreDetachedObservation{}, errOpenBaoProviderStorage
		}
		claim, err := storage.claimForRelease(target.StagingClaim, target.DestinationPV, "longhorn-v2", "driver.longhorn.io",
			target.DestinationVolume.Name, target.Source.Bytes)
		if err != nil || !matchOpenBaoStagedClaim(claim, desired[index]) {
			return [2]nativeRestoreDetachedObservation{}, errOpenBaoProviderStorage
		}
		assets[index] = nativeRestoreDetachedObservation{
			Claim: claim, PV: uniqueOpenBaoObject(storage.pvs, target.DestinationPV.Name),
		}
	}
	return assets, nil
}

func onlyOpenBaoRetirementBinding(target openBaoStorageRebind, pvs, claims []object) bool {
	for _, pv := range pvs {
		ref := valueObject(valueObject(pv, "spec"), "claimRef")
		aliasesBackend := text(pv, "spec", "csi", "volumeHandle") == target.DestinationVolume.Name
		referencesClaim := text(ref, "namespace") == target.StagingClaim.Namespace && text(ref, "name") == target.StagingClaim.Name
		if (aliasesBackend || referencesClaim) && benchmarkIdentity(pv) != target.DestinationPV {
			return false
		}
	}
	found := false
	for _, claim := range claims {
		if text(claim, "spec", "volumeName") != target.DestinationPV.Name {
			continue
		}
		if found || benchmarkIdentity(claim) != target.StagingClaim {
			return false
		}
		found = true
	}
	return found
}
