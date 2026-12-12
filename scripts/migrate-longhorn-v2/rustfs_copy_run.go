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
	} else if err := c.rebindRustFSCopyAttempt(ctx, input, run, source, false); err != nil {
		return err
	}
	for range 30 {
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
		if err := c.advanceRustFSCopyOperation(ctx, cm, record); err != nil {
			if rustFSCanRestoreBeforeStop(record) && ctx.Err() == nil {
				err = errors.Join(err, c.restoreRustFSBeforeStop(ctx, cm, record))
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
		(restoringOriginal && !rustFSCanRestoreStoppedOriginal(record)) ||
		(!restoringOriginal && record.Restore.Requested) ||
		record.Restore.Pod != (benchmarkResource{}) {
		return errors.Join(err, errRustFSCopy)
	}
	prior, err := readFinishedMigrationRun(ctx, c, input.PriorAttempt, record.AttemptSource)
	if err != nil || prior.Attempt != 1 || prior.Path != ".github/workflows/prepare-longhorn-v2-node.yaml" ||
		(prior.Conclusion != "failure" && prior.Conclusion != "cancelled" && prior.Conclusion != "timed_out") {
		return errors.Join(err, errRustFSCopy)
	}
	next := record
	next.AttemptRun, next.AttemptSource = run, source
	return c.advanceRustFSCopy(ctx, cm, record, next)
}

func (c client) advanceRustFSCopyOperation(ctx context.Context, cm object, record rustFSCopyRecord) error {
	if err := sourceCurrent(ctx, c.run, record.AttemptSource); err != nil {
		return err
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
	}
	return errRustFSCopy
}
