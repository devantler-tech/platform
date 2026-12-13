package main

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// corootApplicationResumePaths is the pathspec checked for differences across
// source revisions. The recovery command consumes only Git's exit status.
//
//go:embed coroot_application_resume_paths.txt
var corootApplicationResumePaths string

func corootApplicationResumeScope(r corootApplicationCutoverRecord) (string, error) {
	if !r.valid() || r.Phase == "serving-v2" || r.Rollback == "original-serving" {
		return "", errCorootApplicationCutover
	}
	data, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

func readCorootApplicationInterrupted(ctx context.Context, c client, ordinal int) (corootApplicationCutoverJournal, error) {
	var zero corootApplicationCutoverJournal
	if c.context != "admin@prod" || (ordinal != 0 && ordinal != 1) {
		return zero, errCorootApplicationCutover
	}
	name := (corootApplicationCutoverRecord{Stage: corootApplicationStageRecord{Ordinal: ordinal}}).name()
	cm, err := c.get(ctx, "configmap", "longhorn-system", name, false)
	if err != nil {
		return zero, err
	}
	r, err := readCorootApplicationCutoverRecord(cm, ordinal)
	if err != nil || r.Phase == "serving-v2" || r.Rollback == "original-serving" {
		return zero, errors.Join(err, errCorootApplicationCutover)
	}
	current, err := readFinishedMigrationRun(ctx, c, r.AttemptRun, r.AttemptSource)
	if err != nil || current.Attempt != 1 || current.Path != ".github/workflows/prepare-longhorn-v2-node.yaml" ||
		(current.Conclusion != "failure" && current.Conclusion != "cancelled" && current.Conclusion != "timed_out") {
		return zero, errors.Join(err, errCorootApplicationCutover)
	}
	first, err := readFinishedMigrationRunAttempt(ctx, c, r.AttemptRun, r.AttemptSource, true)
	if err != nil || first != current {
		return zero, errors.Join(err, errCorootApplicationCutover)
	}
	return corootApplicationCutoverJournal{client: c, record: r, identity: benchmarkIdentity(cm)}, nil
}

func resumeCorootApplicationCutover(ctx context.Context, c client, mounts providerTalosMountAPI,
	run, source string, ordinal int, priorRun, confirmation string) (corootApplicationCutoverRecord, error) {
	var zero corootApplicationCutoverRecord
	if mounts == nil {
		return zero, errCorootApplicationCutover
	}
	journal, disks, err := claimCorootApplicationInterruption(ctx, c, run, source, ordinal, priorRun, confirmation, false)
	if err != nil {
		return zero, err
	}
	if err := journal.continueCutover(ctx, mounts, disks); err != nil {
		return zero, err
	}
	return journal.record, nil
}

func rollbackCorootApplicationCutover(ctx context.Context, c client,
	run, source string, ordinal int, priorRun, confirmation string) (corootApplicationCutoverRecord, error) {
	var zero corootApplicationCutoverRecord
	journal, disks, err := claimCorootApplicationInterruption(ctx, c, run, source, ordinal, priorRun, confirmation, true)
	if err != nil {
		return zero, err
	}
	if err := journal.restoreOriginal(ctx, disks); err != nil {
		return zero, err
	}
	return journal.record, nil
}

func claimCorootApplicationInterruption(ctx context.Context, c client, run, source string, ordinal int,
	priorRun, confirmation string, rollback bool) (corootApplicationCutoverJournal, []cnpgRecoveryDiskBinding, error) {
	var zero corootApplicationCutoverJournal
	if !validBenchmarkOwner(run, source) || !retentionDigest.MatchString(confirmation) {
		return zero, nil, errCorootApplicationCutover
	}
	journal, err := readCorootApplicationInterrupted(ctx, c, ordinal)
	if err != nil {
		return zero, nil, err
	}
	r := journal.record
	scope, err := corootApplicationResumeScope(r)
	if err != nil || scope != confirmation || r.AttemptRun != priorRun || priorRun == run || r.Run == run {
		return zero, nil, errors.Join(err, errCorootApplicationCutover)
	}
	if rollback && r.Rollback == "" {
		requested := r
		requested.Rollback = "requested"
		if !r.canRollback(requested) {
			return zero, nil, errCorootApplicationCutover
		}
	}
	if !rollback && r.Rollback != "" {
		return zero, nil, errCorootApplicationCutover
	}
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return zero, nil, err
	}
	if err := verifyCorootApplicationResumeInputs(ctx, c, r.AttemptSource, source); err != nil {
		return zero, nil, err
	}
	executor, err := corootKeeperFenceUser(ctx, c)
	if err != nil || executor != r.Executor {
		return zero, nil, errors.Join(err, errCorootApplicationCutover)
	}
	native := temporaryV2Activation{c: c, source: source, owner: run, pools: c.inventoryPools}
	storage, err := native.observeRecoveryStorage(ctx, nil)
	if err != nil {
		return zero, nil, err
	}
	next := r
	next.AttemptRun, next.AttemptSource = run, source
	if err := journal.write(ctx, next); err != nil {
		return zero, nil, err
	}
	return journal, storage.Disks, nil
}

func verifyCorootApplicationResumeInputs(ctx context.Context, c client, previous, current string) error {
	if previous == current {
		return nil
	}
	if _, err := c.run(ctx, nil, "git", "merge-base", "--is-ancestor", previous, current); err != nil {
		return errors.Join(err, errCorootApplicationCutover)
	}
	_, err := c.run(ctx, nil, "git", append([]string{"diff", "--quiet", "--no-ext-diff", previous, current, "--"},
		strings.Fields(corootApplicationResumePaths)...)...)
	if err != nil {
		return errors.Join(err, errCorootApplicationCutover)
	}
	return nil
}
