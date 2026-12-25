package main

import (
	"context"
	"errors"
	"time"
)

// The stage claim name is part of the serving template. After a verified
// copy is rolled back, release the claim binding while retaining its PV,
// backend and immutable copy receipt. The next stage can use the same name
// for genuinely new storage.
func (c client) prepareRustFSStageReplacement(ctx context.Context, stageCM object, initial rustFSStageRecord) (bool, error) {
	copyCM, err := c.get(ctx, "configmap", "longhorn-system", rustFSCopyJournalName, true)
	if err != nil || copyCM == nil {
		return false, err
	}
	prior, err := readRustFSCopyRecord(copyCM)
	if err != nil || !rustFSRollbackRecorded(prior) || prior.AttemptRun == initial.Run ||
		prior.Original.Claim != initial.Original || prior.Original.PV != initial.OriginalPV ||
		prior.Original.Volume != initial.OriginalVolume {
		return false, errors.Join(err, errRustFSStage)
	}
	if prior.Digest == "" {
		return false, nil
	}
	archive, err := c.get(ctx, "configmap", "longhorn-system", rustFSArchiveName(prior), true)
	if err != nil {
		return false, err
	}
	if archive != nil && matchRustFSArchivedCopy(archive, copyCM, prior) != nil {
		return false, errRustFSStage
	}
	if benchmarkIdentity(stageCM) != prior.StageID {
		if archive == nil {
			return false, errRustFSStage
		}
		return false, c.verifyRustFSReleasedStageBackend(ctx, prior.Stage)
	}
	stage, err := readRustFSStageRecord(stageCM)
	if err != nil || !stage.Detached || !sameRustFSStageStorage(stage, prior.Stage) {
		return false, errors.Join(err, errRustFSStage)
	}
	previous, err := readFirstFinishedRustFSRun(ctx, c, prior.AttemptRun, prior.AttemptSource)
	if err != nil {
		return false, err
	}
	switch previous.Conclusion {
	case "success", "failure", "cancelled", "timed_out":
	default:
		return false, errRustFSStage
	}
	if err := c.verifyRustFSArchivedFencesAbsent(ctx, prior); err != nil {
		return false, err
	}
	_, held, err := c.observeRustFSService(ctx, prior)
	if err != nil || held {
		return false, errors.Join(err, errRustFSStage)
	}
	if err := c.releaseRustFSVerifiedStageClaim(ctx, stage, copyCM, archive, prior, initial); err != nil {
		return false, err
	}
	path := "/api/v1/namespaces/longhorn-system/configmaps/" + rustFSStageRecordName
	if err := c.deleteObserved(ctx, initial.AttemptSource, path, stageCM); err != nil {
		return false, err
	}
	return true, c.waitForRustFSStageObjectRemoval(ctx, "configmap", prior.StageID)
}

func (c client) releaseRustFSVerifiedStageClaim(ctx context.Context, stage rustFSStageRecord, copyCM, archive object,
	prior rustFSCopyRecord, initial rustFSStageRecord) error {
	claim, err := c.get(ctx, "persistentvolumeclaim", rustFSNamespace, rustFSTarget, true)
	if err != nil || (claim != nil && benchmarkIdentity(claim) != stage.Claim) {
		return errors.Join(err, errRustFSStage)
	}
	if claim != nil && value(claim, "metadata", "deletionTimestamp") == nil {
		size := rustFSSize
		activation := temporaryV2Activation{c: c, source: initial.AttemptSource, owner: initial.AttemptRun, pools: c.inventoryPools}
		capacity, err := activation.observeRecoveryStorage(ctx, &size)
		if err != nil || len(capacity.Targets) != len(temporaryV2Selections) {
			return errors.Join(err, errRustFSStage)
		}
		if err := c.verifyRustFSStageDetached(ctx, stage); err != nil {
			return err
		}
		if err := c.retainRustFSArchivedCopy(ctx, copyCM, prior, initial.AttemptSource); err != nil {
			return err
		}
		if err := c.verifyRustFSStageDetached(ctx, stage); err != nil {
			return err
		}
		path := "/api/v1/namespaces/" + rustFSNamespace + "/persistentvolumeclaims/" + rustFSTarget
		if err := c.deleteObserved(ctx, initial.AttemptSource, path, claim); err != nil {
			return err
		}
	} else if archive == nil {
		return errRustFSStage
	}
	if err := c.waitForRustFSStageObjectRemoval(ctx, "persistentvolumeclaim", stage.Claim); err != nil {
		return err
	}
	return waitReadyWithin(ctx, 2*time.Minute, func(ctx context.Context) error {
		return c.verifyRustFSReleasedStageBackend(ctx, stage)
	})
}

func (c client) waitForRustFSStageObjectRemoval(ctx context.Context, kind string, original benchmarkResource) error {
	return waitReadyWithin(ctx, 2*time.Minute, func(ctx context.Context) error {
		current, err := c.get(ctx, kind, original.Namespace, original.Name, true)
		if err != nil || current == nil {
			return err
		}
		if benchmarkIdentity(current) != original {
			return errors.Join(errReadinessTerminal, errRustFSStage)
		}
		return errRustFSStage
	})
}

func (c client) verifyRustFSReleasedStageBackend(ctx context.Context, stage rustFSStageRecord) error {
	pv, err := c.get(ctx, "persistentvolume", "", stage.PV.Name, false)
	if err != nil || !retainedPVBinding(pv, stage.PV, stage.Claim, rustFSNamespace, "longhorn-v2", "driver.longhorn.io", stage.Volume.Name) ||
		text(pv, "spec", "capacity", "storage") != rustFSSize {
		return errors.Join(errReadinessTerminal, err, errRustFSStage)
	}
	if text(pv, "status", "phase") != "Released" {
		return errRustFSStage
	}
	if _, err := c.readIdleV2StageBackend(ctx, stage.Volume, rustFSBytes, errRustFSStage); err != nil {
		return err
	}
	return c.verifyV2StageHasNoCSIAttachment(ctx, stage.PV.Name, stage.Volume.Name, errRustFSStage)
}
