package main

import (
	"context"
	"errors"
	"time"
)

func corootApplicationCutoverPeer(stage corootApplicationStageRecord, prior corootApplicationCutoverRecord) (benchmarkResource, error) {
	var zero benchmarkResource
	if stage.Ordinal != 0 && stage.Ordinal != 1 {
		return zero, errCorootApplicationCutover
	}
	other := 1 - stage.Ordinal
	if prior == (corootApplicationCutoverRecord{}) {
		return stage.Before.Members[other].Pod, nil
	}
	if prior.valid() && prior.Phase == "serving-v2" && prior.Stage.Ordinal == other && stage.matchesSourceLineage(prior.Stage.Before) {
		return prior.Serving, nil
	}
	return zero, errCorootApplicationCutover
}

func readCorootApplicationPreflight(ctx context.Context, c client, run, source string, ordinal int, disks []cnpgRecoveryDiskBinding) (corootApplicationCutoverRecord, error) {
	var zero, prior corootApplicationCutoverRecord
	if c.context != "admin@prod" || !validBenchmarkOwner(run, source) || (ordinal != 0 && ordinal != 1) {
		return zero, errCorootApplicationCutover
	}
	var stage corootApplicationStageRecord
	other := 1 - ordinal
	name := (corootApplicationCutoverRecord{Stage: corootApplicationStageRecord{Ordinal: other}}).name()
	cm, err := c.get(ctx, "configmap", "longhorn-system", name, true)
	if err != nil {
		return zero, err
	}
	if cm == nil {
		stages, err := readCorootApplicationCutoverReservations(ctx, c, run, source, disks)
		if err != nil {
			return zero, err
		}
		stage = stages[ordinal]
	} else {
		prior, err = readCorootApplicationCutoverRecord(cm, other)
		if err != nil || prior.Phase != "serving-v2" || prior.AttemptRun == run {
			return zero, errors.Join(err, errCorootApplicationCutover)
		}
		if err := verifiedCorootApplicationRun(ctx, c, prior.AttemptRun, prior.AttemptSource); err != nil {
			return zero, err
		}
		stageName := (corootApplicationStageRecord{Ordinal: ordinal}).name()
		cm, err = c.get(ctx, "configmap", "longhorn-system", stageName, false)
		if err != nil {
			return zero, err
		}
		stage, err = readCorootApplicationStageRecord(cm, stageName)
		if err != nil {
			return zero, err
		}
		if err := verifiedCorootApplicationRun(ctx, c, stage.AttemptRun, stage.AttemptSource); err != nil {
			return zero, err
		}
	}
	peer, err := corootApplicationCutoverPeer(stage, prior)
	if err != nil {
		return zero, err
	}
	owner, err := c.get(ctx, "coroots.coroot.com", corootApplicationNamespace, "coroot", false)
	if err != nil || !recoveredNativeObject(owner, "coroot.com/v1", "Coroot", corootApplicationNamespace) {
		return zero, errors.Join(err, errCorootApplicationCutover)
	}
	executor, err := corootKeeperFenceUser(ctx, c)
	if err != nil {
		return zero, err
	}
	member := stage.Before.Members[ordinal]
	backup, err := c.selectCorootApplicationBackup(ctx, member, time.Now())
	if err != nil {
		return zero, err
	}
	pod, err := c.get(ctx, "pod", member.Pod.Namespace, member.Pod.Name, false)
	if err != nil {
		return zero, err
	}
	process, running := corootApplicationProcess(pod, member)
	plan := corootApplicationCutoverRecord{Run: run, Source: source, AttemptRun: run, AttemptSource: source,
		Phase: "planned", Executor: executor, Stage: stage, Backup: backup, Owner: benchmarkIdentity(owner), Peer: peer, Process: process}
	if !running || !plan.valid() || (prior != (corootApplicationCutoverRecord{}) && !corootApplicationV2PeerMatches(plan, prior)) {
		return zero, errCorootApplicationCutover
	}
	return plan, nil
}

func verifiedCorootApplicationRun(ctx context.Context, c client, run, source string) error {
	receipt, err := readFinishedMigrationRun(ctx, c, run, source)
	if err != nil || receipt.Attempt != 1 || receipt.Conclusion != "success" ||
		receipt.Path != ".github/workflows/prepare-longhorn-v2-node.yaml" {
		return errors.Join(err, errCorootApplicationCutover)
	}
	return nil
}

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
		if err := verifiedCorootApplicationRun(ctx, c, stage.AttemptRun, stage.AttemptSource); err != nil {
			return zero, err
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
