package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

func corootApplicationCutoverConfirmation(plan corootApplicationCutoverRecord) (string, error) {
	if !plan.valid() || plan.Phase != "planned" || plan.Creating != "" {
		return "", errCorootApplicationCutover
	}
	scope := struct {
		Version          int
		Source, Executor string
		Stage            corootApplicationStageRecord
		Backup           corootApplicationBackup
		Owner, Peer      benchmarkResource
		Process          corootClickHouseProcess
	}{1, plan.Source, plan.Executor, plan.Stage, plan.Backup, plan.Owner, plan.Peer, plan.Process}
	encoded, err := json.Marshal(scope)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(encoded)), nil
}

func (j corootApplicationCutoverJournal) verifyEvictable(ctx context.Context, mounts providerTalosMountAPI, disks []cnpgRecoveryDiskBinding) error {
	r := j.record
	if j.client.context != "admin@prod" || !r.valid() {
		return errCorootApplicationCutover
	}
	if err := j.verifyServingPeer(ctx, disks); err != nil {
		return err
	}
	sources := r.Stage.Before
	controller, err := j.client.get(ctx, "statefulset", corootApplicationNamespace, corootApplication, false)
	if err != nil || !corootApplicationCutoverControllerMatches(controller, r, 2) {
		return errors.Join(err, errCorootApplicationCutover)
	}
	budget, err := j.client.get(ctx, "poddisruptionbudget", corootApplicationNamespace, corootApplication, false)
	if err != nil || benchmarkIdentity(budget) != sources.Budget || !corootApplicationBudgetMatches(budget, controller, 2) ||
		!conditionsTrue(valueObject(budget, "status"), "DisruptionAllowed") {
		return errors.Join(err, errCorootApplicationCutover)
	}
	ordinal := r.Stage.Ordinal
	member, err := readCorootApplicationMember(ctx, j.client, sources, ordinal)
	if err != nil {
		return err
	}
	expected := sources.Members[ordinal]
	expected.Source.ClaimVersion, expected.Source.PVVersion = member.Source.ClaimVersion, member.Source.PVVersion
	if member != expected || !verifyCorootApplicationEndpoints(ctx, j.client, sources.Service, member.Pod, r.Peer) {
		return errCorootApplicationCutover
	}
	pod, err := j.client.get(ctx, "pod", member.Pod.Namespace, member.Pod.Name, false)
	process, running := corootApplicationProcess(pod, member)
	if err != nil || !running || process != r.Process || value(pod, "metadata", "deletionTimestamp") != nil {
		return errors.Join(err, errCorootApplicationCutover)
	}
	sources.Members[ordinal] = member
	used, err := readCorootApplicationSourceUsed(ctx, j.client, mounts, sources, ordinal)
	if err != nil || used == 0 || used >= r.Stage.FreeBytes {
		return errors.Join(err, errCorootApplicationCopySpace)
	}
	reservation := corootApplicationStage{c: j.client, record: r.Stage}
	if err := reservation.verifyDetachedReservation(ctx, corootApplicationStageClaim(r.Stage.Run, r.Stage.Source), disks); err != nil {
		return err
	}
	backup, err := j.client.selectCorootApplicationBackup(ctx, member, time.Now())
	if err != nil || backup != r.Backup {
		return errors.Join(err, errCorootApplicationBackup)
	}
	return nil
}

func (j *corootApplicationCutoverJournal) continueCutover(ctx context.Context, mounts providerTalosMountAPI, disks []cnpgRecoveryDiskBinding) error {
	for j.record.Phase != "serving-v2" {
		r := j.record
		if !r.valid() || !commandContextActive(ctx) {
			return errCorootApplicationCutover
		}
		var err error
		switch r.Phase {
		case "planned":
			err = j.createAsset(ctx, "pod-policy-created", disks)
		case "pod-policy-created":
			err = j.createAsset(ctx, "pod-binding-created", disks)
		case "pod-binding-created":
			err = j.createAsset(ctx, "claim-policy-created", disks)
		case "claim-policy-created":
			err = j.createAsset(ctx, "claim-binding-created", disks)
		case "claim-binding-created":
			err = j.verifyFencesReady(ctx)
		case "fences-ready", "eviction-requested", "original-stopped":
			if err := j.proveFences(ctx); err != nil {
				return err
			}
			err = j.stopOriginal(ctx,
				func(ctx context.Context) error { return j.verifyEvictable(ctx, mounts, disks) },
				func(ctx context.Context) error { return j.verifyServingPeer(ctx, disks) })
			if err == nil {
				err = j.createAsset(ctx, "copy-policy-created", disks)
			}
		case "copy-policy-created":
			err = j.createAsset(ctx, "copy-gate-created", disks)
		case "copy-gate-created":
			err = j.createAsset(ctx, "copy-pod-created", disks)
		case "copy-pod-created", "copy-permitted":
			err = j.verifyAndRunCopy(ctx, disks)
		case "copy-verified":
			err = j.retireCopy(ctx, disks)
		case "copy-retired", "release-requested":
			err = j.releaseCopiedClaims(ctx, disks)
		case "storage-released", "replacement-requested", "replacement-created":
			err = j.rebindCopiedStorage(ctx, disks)
		case "destination-bound", "activation-requested", "activation-released", "replacement-verified":
			err = j.activateReplacement(ctx, disks)
		default:
			return errCorootApplicationCutover
		}
		if err != nil {
			return fmt.Errorf("Coroot application cutover held at %s: %w", j.record.Phase, err)
		}
		if j.record == r {
			return errCorootApplicationCutover
		}
	}
	serving, err := j.verifyReplacementStorage(ctx, disks)
	if err != nil || serving != j.record.Serving {
		return errors.Join(err, errCorootApplicationCutover)
	}
	return nil
}
