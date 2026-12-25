package main

import (
	"context"
	"errors"
)

var errRustFSV2ProcessChanged = errors.New("RustFS restarted before the first routed process could be verified")

// A journal write can succeed before the initiating workflow reads it back.
// Check the recorded result without rebinding a completed attempt or replaying
// any write. Normal client writes are allowed after the verified transfer.
func (c client) confirmRustFSCopyCompletion(ctx context.Context, input rustFSCopyInput, source string, restoringOriginal bool) (bool, error) {
	cm, err := c.get(ctx, "configmap", "longhorn-system", rustFSCopyJournalName, false)
	if err != nil {
		return false, err
	}
	r, err := readRustFSCopyRecord(cm)
	if err != nil {
		return false, err
	}
	earlyOriginal := r.Phase == "original-serving" && r.EarlyRestore
	complete := r.Phase == "serving-v2" || r.Restore.Pod != (benchmarkResource{}) || (restoringOriginal && earlyOriginal)
	if !complete {
		return false, nil
	}
	if r.Stage.AttemptRun != input.StageRun || r.AttemptRun != input.PriorAttempt ||
		restoringOriginal != (r.Restore.Pod != (benchmarkResource{}) || earlyOriginal) {
		return false, errRustFSCopy
	}
	if err := verifyInterruptedRustFSCopyAttempt(ctx, c, r.AttemptRun, r.AttemptSource); err != nil {
		return false, err
	}
	if earlyOriginal {
		if err := c.verifyRustFSEarlyOriginalAvailable(ctx, r, true); err != nil {
			return false, err
		}
	} else if restoringOriginal {
		if _, err := c.proveRustFSOriginalRestored(ctx, r, false, false); err != nil {
			return false, err
		}
	} else if err := c.confirmRustFSV2Serving(ctx, r, source); err != nil {
		return false, err
	}
	fresh, err := c.get(ctx, "configmap", "longhorn-system", rustFSCopyJournalName, false)
	final, decodeErr := readRustFSCopyRecord(fresh)
	if err != nil || decodeErr != nil || benchmarkIdentity(fresh) != benchmarkIdentity(cm) || final != r {
		return false, errors.Join(err, decodeErr, errRustFSCopy)
	}
	return true, sourceCurrent(ctx, c.run, source)
}

func (c client) confirmRustFSV2Serving(ctx context.Context, r rustFSCopyRecord, source string) error {
	retained := rustFSRetainedClaimFence(r)
	if err := c.proveRustFSRetainedClaimFence(ctx, r, retained, source); err != nil {
		return err
	}
	activation := temporaryV2Activation{c: c, source: source, owner: r.AttemptRun, pools: c.inventoryPools}
	storage, err := activation.observeRecoveryStorage(ctx, nil)
	if err != nil {
		return err
	}
	if err := c.verifyRustFSExposedV2(ctx, r, storage, matchesRustFSStageClaim); err != nil {
		return err
	}
	_, err = observeBenchmarkReferenceFence(ctx, c, retained, r.RetainedClaimFence)
	return err
}

func (c client) verifyRustFSExposedV2(ctx context.Context, r rustFSCopyRecord, storage cnpgStorageEnvironment,
	matchesClaim func(object, rustFSStageRecord) bool,
) error {
	if r.Phase == "v2-verified" {
		if err := c.verifyRustFSWitnessedProcess(ctx, r); err != nil {
			return errors.Join(errReadinessTerminal, err)
		}
	}
	before, err := c.readRustFSV2Serving(ctx, r, storage, true, matchesClaim)
	if err != nil {
		return err
	}
	if r.Phase == "v2-verified" && !r.witnessedV2Process(before) {
		return errors.Join(errReadinessTerminal, errRustFSV2ProcessChanged)
	}
	if err := c.verifyRustFSObjectRead(ctx, before.Pod); err != nil {
		return err
	}
	after, err := c.readRustFSV2Serving(ctx, r, storage, true, matchesClaim)
	if err == nil && r.Phase == "v2-verified" && !r.witnessedV2Process(after) {
		return errors.Join(errReadinessTerminal, errRustFSV2ProcessChanged)
	}
	if err != nil || after != before {
		return errors.Join(err, errRustFSCopy)
	}
	return nil
}
