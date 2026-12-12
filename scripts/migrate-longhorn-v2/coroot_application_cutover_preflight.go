package main

import (
	"context"
	"errors"
)

func corootApplicationCutoverReservationsMatch(current corootApplicationSources, stages [2]corootApplicationStageRecord, run, source string) bool {
	if stages[0].Run == stages[1].Run || stages[0].AttemptRun == stages[1].AttemptRun {
		return false
	}
	seen := map[string]bool{}
	for _, member := range current.Members {
		for _, uid := range []string{member.Source.ClaimUID, member.Source.PVUID} {
			if seen[uid] || !isolationUID.MatchString(uid) {
				return false
			}
			seen[uid] = true
		}
	}
	for ordinal, stage := range stages {
		if _, err := corootApplicationCopySource(stage, run, source); err != nil ||
			stage.Ordinal != ordinal || !stage.matchesSourceLineage(current) {
			return false
		}
		for _, id := range []benchmarkResource{stage.Claim, stage.Pod, stage.PV, stage.Volume} {
			if seen[id.UID] {
				return false
			}
			seen[id.UID] = true
		}
	}
	return true
}

func readCorootApplicationCutoverReservations(ctx context.Context, c client, run, source string,
	disks []cnpgRecoveryDiskBinding) ([2]corootApplicationStageRecord, error) {
	var zero, stages [2]corootApplicationStageRecord
	if c.context != "admin@prod" || !validBenchmarkOwner(run, source) {
		return zero, errCorootApplicationCutover
	}
	current, err := readCorootApplicationSources(ctx, c)
	if err != nil {
		return zero, err
	}
	var identities [2]benchmarkResource
	for ordinal := range stages {
		name := (corootApplicationStageRecord{Ordinal: ordinal}).name()
		cm, err := c.get(ctx, "configmap", "longhorn-system", name, false)
		if err != nil {
			return zero, err
		}
		stages[ordinal], err = readCorootApplicationStageRecord(cm, name)
		if err != nil {
			return zero, err
		}
		identities[ordinal] = benchmarkIdentity(cm)
	}
	if !corootApplicationCutoverReservationsMatch(current, stages, run, source) {
		return zero, errCorootApplicationCutover
	}
	for _, stage := range stages {
		receipt, err := readFinishedMigrationRun(ctx, c, stage.AttemptRun, stage.AttemptSource)
		if err != nil || receipt.Attempt != 1 || receipt.Conclusion != "success" ||
			receipt.Path != ".github/workflows/prepare-longhorn-v2-node.yaml" {
			return zero, errors.Join(err, errCorootApplicationCutover)
		}
		reservation := corootApplicationStage{c: c, record: stage}
		if err := reservation.verifyDetachedReservation(ctx, corootApplicationStageClaim(stage.Run, stage.Source), disks); err != nil {
			return zero, err
		}
	}
	for ordinal, stage := range stages {
		cm, err := c.get(ctx, "configmap", "longhorn-system", stage.name(), false)
		observed, decodeErr := readCorootApplicationStageRecord(cm, stage.name())
		if err != nil || decodeErr != nil || observed != stage || benchmarkIdentity(cm) != identities[ordinal] {
			return zero, errors.Join(err, decodeErr, errCorootApplicationCutover)
		}
	}
	current, err = readCorootApplicationSources(ctx, c)
	if err != nil || !corootApplicationCutoverReservationsMatch(current, stages, run, source) {
		return zero, errors.Join(err, errCorootApplicationCutover)
	}
	return stages, nil
}
