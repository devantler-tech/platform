package main

import (
	"context"
	"errors"
)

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
	complete := r.Phase == "serving-v2" || r.Restore.Pod != (benchmarkResource{})
	if !complete {
		return false, nil
	}
	if r.Stage.AttemptRun != input.StageRun || r.AttemptRun != input.PriorAttempt ||
		restoringOriginal != (r.Restore.Pod != (benchmarkResource{})) {
		return false, errRustFSCopy
	}
	if err := verifyInterruptedRustFSCopyAttempt(ctx, c, r.AttemptRun, r.AttemptSource); err != nil {
		return false, err
	}
	if restoringOriginal {
		original, err := c.proveRustFSOriginalRestored(ctx, r, false, false)
		if err != nil || original.Pod != r.Restore.Pod {
			return false, errors.Join(err, errRustFSCopy)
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
	activation := temporaryV2Activation{c: c, source: source, owner: r.AttemptRun, pools: c.inventoryPools}
	storage, err := activation.observeRecoveryStorage(ctx, nil)
	if err != nil {
		return err
	}
	before, err := c.readRustFSV2Serving(ctx, r, storage.Disks, true)
	if err != nil || before.Pod != r.ServingPod {
		return errors.Join(err, errRustFSCopy)
	}
	if _, err := c.rustFSObjectWitness(ctx, before.Pod); err != nil {
		return err
	}
	after, err := c.readRustFSV2Serving(ctx, r, storage.Disks, true)
	if err != nil || after != before {
		return errors.Join(err, errRustFSCopy)
	}
	return nil
}
