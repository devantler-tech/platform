package main

import (
	"context"
	"errors"
	"fmt"
	"time"
)

func runRustFSCopy(ctx context.Context, c client, run, source string, input rustFSCopyInput) error {
	if c.context != "admin@prod" || !validBenchmarkOwner(run, source) || !validCanonicalRunID(input.StageRun) ||
		run == input.StageRun || run == input.PriorAttempt || sourceCurrent(ctx, c.run, source) != nil {
		return errRustFSCopy
	}
	ctx, cancel := context.WithTimeout(ctx, 85*time.Minute)
	defer cancel()
	if input.PriorAttempt == "" {
		prep, err := c.readRustFSCopyPreflight(ctx, input.StageRun, run, source)
		if err != nil {
			return err
		}
		if _, err := c.beginRustFSCopy(ctx, prep, run, source); err != nil {
			return err
		}
	} else {
		complete, err := c.confirmRustFSCopyCompletion(ctx, input, source, false)
		if err != nil || complete {
			return err
		}
		if err := c.rebindRustFSCopyAttempt(ctx, input, run, source, false); err != nil {
			return err
		}
	}
	const maxAdvances = 36
	for pass := range maxAdvances + 1 {
		cm, err := c.get(ctx, "configmap", "longhorn-system", rustFSCopyJournalName, false)
		if err != nil {
			return err
		}
		record, err := readRustFSCopyRecord(cm)
		if err != nil || record.AttemptRun != run || record.AttemptSource != source || record.Stage.AttemptRun != input.StageRun ||
			record.Restore.Requested {
			return errors.Join(err, errRustFSCopy)
		}
		if record.Phase == "serving-v2" {
			return nil
		}
		if record.Phase == "original-serving" {
			return errors.New("RustFS cutover stopped and the original writer was restored")
		}
		if pass == maxAdvances {
			break
		}
		if err := c.advanceRustFSCopyOperation(ctx, cm, record); err != nil {
			if rustFSCanRestoreBeforeStop(record) && !record.EarlyRestore && ctx.Err() == nil {
				err = errors.Join(err, c.requestRustFSEarlyRestore(ctx, cm, record))
			}
			return fmt.Errorf("RustFS migration held in %s: %w", record.Phase, err)
		}
	}
	return errRustFSCopy
}

func (c client) rebindRustFSCopyAttempt(ctx context.Context, input rustFSCopyInput, run, source string, restoringOriginal bool) error {
	cm, err := c.get(ctx, "configmap", "longhorn-system", rustFSCopyJournalName, false)
	if err != nil {
		return err
	}
	record, err := readRustFSCopyRecord(cm)
	if err != nil || record.Stage.AttemptRun != input.StageRun || record.AttemptRun != input.PriorAttempt ||
		record.Phase == "serving-v2" || record.Phase == "original-serving" ||
		(restoringOriginal && !rustFSCanRestoreStoppedOriginal(record) && !rustFSCanRestoreBeforeStop(record)) ||
		(!restoringOriginal && record.Restore.Requested) ||
		record.Restore.Pod != (benchmarkResource{}) {
		return errors.Join(err, errRustFSCopy)
	}
	if err := verifyInterruptedRustFSCopyAttempt(ctx, c, input.PriorAttempt, record.AttemptSource); err != nil {
		return errors.Join(err, errRustFSCopy)
	}
	next := record
	next.AttemptRun, next.AttemptSource = run, source
	return c.advanceRustFSCopy(ctx, cm, record, next)
}

func verifyInterruptedRustFSCopyAttempt(ctx context.Context, c client, run, source string) error {
	first, err := readFirstFinishedRustFSRun(ctx, c, run, source)
	if err != nil {
		return err
	}
	switch first.Conclusion {
	case "failure", "cancelled", "timed_out":
		return nil
	}
	return errRustFSCopy
}

func readFirstFinishedRustFSRun(ctx context.Context, c client, run, source string) (finishedMigrationRun, error) {
	const path = ".github/workflows/prepare-longhorn-v2-node.yaml"
	latest, err := readFinishedMigrationRun(ctx, c, run, source)
	if err != nil || latest.Path != path {
		return finishedMigrationRun{}, errors.Join(err, errRustFSCopy)
	}
	if latest.Attempt == 1 {
		return latest, nil
	}
	first, err := readFinishedMigrationRunAttempt(ctx, c, run, source, true)
	if err != nil || first.Path != path {
		return finishedMigrationRun{}, errors.Join(err, errRustFSCopy)
	}
	return first, nil
}

func (c client) advanceRustFSCopyOperation(ctx context.Context, cm object, record rustFSCopyRecord) error {
	if err := sourceCurrent(ctx, c.run, record.AttemptSource); err != nil {
		return err
	}
	if record.EarlyRestore {
		return c.restoreRustFSBeforeStop(ctx, cm, record)
	}
	switch record.Phase {
	case "qualified":
		next := record
		next.Phase = "marker-requested"
		return c.advanceRustFSCopy(ctx, cm, record, next)
	case "marker-requested":
		return c.rustFSCopyMarkerStep(ctx, cm, record)
	case "marker-observed":
		return c.rustFSCopyRequestStop(ctx, cm, record)
	case "source-stop-requested":
		return c.rustFSCopyStopStep(ctx, cm, record)
	case "source-stopped":
		return c.rustFSCopySourceStopped(ctx, cm, record)
	case "copy-requested":
		return c.rustFSCopyDataStep(ctx, cm, record)
	case "copy-verified":
		return c.retireRustFSCopyWorker(ctx, cm, record)
	case "activation-requested", "v2-start-requested":
		return c.rustFSCopyActivationStep(ctx, cm, record)
	case "v2-verified":
		return c.exposeRustFSVerifiedV2(ctx, cm, record)
	}
	return errRustFSCopy
}

func (c client) requestRustFSEarlyRestore(ctx context.Context, cm object, r rustFSCopyRecord) error {
	if !rustFSCanRestoreBeforeStop(r) || r.EarlyRestore {
		return errRustFSCopy
	}
	if _, _, err := c.readRustFSUnstoppedOriginal(ctx, r); err != nil {
		return err
	}
	next := r
	next.EarlyRestore = true
	if err := c.advanceRustFSCopy(ctx, cm, r, next); err != nil {
		return err
	}
	for range 4 {
		current, err := c.get(ctx, "configmap", "longhorn-system", rustFSCopyJournalName, false)
		observed, decodeErr := readRustFSCopyRecord(current)
		if err != nil || decodeErr != nil || benchmarkIdentity(current) != benchmarkIdentity(cm) ||
			observed.Run != r.Run || observed.AttemptRun != r.AttemptRun || observed.AttemptSource != r.AttemptSource || !observed.EarlyRestore {
			return errors.Join(err, decodeErr, errRustFSCopy)
		}
		if observed.Phase == "original-serving" {
			return nil
		}
		if err := c.restoreRustFSBeforeStop(ctx, current, observed); err != nil {
			return err
		}
	}
	return errRustFSCopy
}
