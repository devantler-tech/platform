package main

import (
	"context"
	"errors"
	"maps"
	"time"
)

const rustFSArchiveStage = "storage.platform.devantler.tech/rustfs-stage-uid"

func rustFSArchiveName(r rustFSCopyRecord) string {
	return rustFSCopyJournalName + "-archive-" + r.Run
}

func rustFSRollbackRecorded(r rustFSCopyRecord) bool {
	return r.Phase == "original-serving" || r.Restore.Pod != (benchmarkResource{})
}

func readRustFSArchivedCopy(cm object) (rustFSCopyRecord, error) {
	var zero rustFSCopyRecord
	if !recoveredNativeObject(cm, "v1", "ConfigMap", "longhorn-system") || value(cm, "immutable") != true {
		return zero, errRustFSCopy
	}
	checkpoint := maps.Clone(cm)
	metadata := maps.Clone(valueObject(cm, "metadata"))
	metadata["name"] = rustFSCopyJournalName
	checkpoint["metadata"] = metadata
	r, err := readRustFSCopyRecord(checkpoint)
	if err != nil || !rustFSRollbackRecorded(r) || text(cm, "metadata", "name") != rustFSArchiveName(r) ||
		text(cm, "metadata", "labels", rustFSArchiveStage) != r.StageID.UID {
		return zero, errors.Join(err, errRustFSCopy)
	}
	return r, nil
}

func (c client) archiveRustFSRolledBackCopy(ctx context.Context, cm object, prep rustFSCopyPreflight, source string) error {
	prior, err := readRustFSCopyRecord(cm)
	if err != nil || !rustFSRollbackRecorded(prior) || prep.Service != prior.Service ||
		prep.Original.Claim != prior.Original.Claim || prep.Original.PV != prior.Original.PV ||
		prep.Original.Volume != prior.Original.Volume || prep.Original.Deployment != prior.Original.Deployment ||
		prep.Original.Release != prior.Original.Release {
		return errors.Join(err, errRustFSCopy)
	}
	if prep.StageID == prior.StageID {
		if !sameRustFSStageStorage(prep.Stage, prior.Stage) || prior.Digest != "" {
			return errRustFSCopy
		}
	} else if prep.Stage.Claim == prior.Stage.Claim || prep.Stage.PV == prior.Stage.PV || prep.Stage.Volume == prior.Stage.Volume {
		return errRustFSCopy
	}
	_, held, err := c.observeRustFSService(ctx, prior)
	if err != nil || held {
		return errors.Join(err, errRustFSCopy)
	}
	if err := c.verifyRustFSArchivedFencesAbsent(ctx, prior); err != nil {
		return err
	}
	if err := c.verifyRustFSStageDetached(ctx, prep.Stage); err != nil {
		return err
	}
	if err := c.retainRustFSArchivedCopy(ctx, cm, prior, source); err != nil {
		return err
	}
	live, err := readRustFSSource(ctx, c)
	if err != nil || live != prep.Original {
		return errors.Join(err, errRustFSCopy)
	}
	path := "/api/v1/namespaces/longhorn-system/configmaps/" + rustFSCopyJournalName
	if err := c.deleteObserved(ctx, source, path, cm); err != nil {
		return err
	}
	return waitReadyWithin(ctx, time.Minute, func(ctx context.Context) error {
		remaining, err := c.get(ctx, "configmap", "longhorn-system", rustFSCopyJournalName, true)
		if err != nil || remaining == nil {
			return err
		}
		if benchmarkIdentity(remaining) != benchmarkIdentity(cm) {
			return errors.Join(errReadinessTerminal, errRustFSCopy)
		}
		return errRustFSCopy
	})
}

func (c client) retainRustFSArchivedCopy(ctx context.Context, cm object, prior rustFSCopyRecord, source string) error {
	archive := rustFSArchiveName(prior)
	saved, err := c.get(ctx, "configmap", "longhorn-system", archive, true)
	if err != nil {
		return err
	}
	if saved == nil {
		desired := object{
			"kind": "ConfigMap", "apiVersion": "v1", "immutable": true,
			"metadata": object{"name": archive, "namespace": "longhorn-system",
				"labels":      object{rustFSArchiveStage: prior.StageID.UID},
				"annotations": object{rustFSCopyOwner: prior.Run + ":" + prior.Source}},
			"data": object{"record": text(cm, "data", "record")},
		}
		if _, err := c.create(ctx, source, desired); err != nil {
			return err
		}
		saved, err = c.get(ctx, "configmap", "longhorn-system", archive, false)
		if err != nil {
			return err
		}
	}
	return matchRustFSArchivedCopy(saved, cm, prior)
}

func matchRustFSArchivedCopy(saved, current object, prior rustFSCopyRecord) error {
	actual, err := readRustFSArchivedCopy(saved)
	if err != nil || actual != prior || text(saved, "data", "record") != text(current, "data", "record") {
		return errors.Join(err, errRustFSCopy)
	}
	return nil
}

func (c client) verifyRustFSArchivedFencesAbsent(ctx context.Context, r rustFSCopyRecord) error {
	policies, err := rustFSCopyPolicies(r)
	if err != nil {
		return err
	}
	if r.ActivationReplicaSet != (benchmarkResource{}) {
		policy, err := rustFSActivationFence(r)
		if err != nil {
			return err
		}
		policies = append(policies, policy)
	}
	if r.Restore.ReplicaSet != (benchmarkResource{}) {
		policies = append(policies, rustFSOriginalRestoreFence(r))
	}
	for _, policy := range policies {
		current, binding, err := c.readRustFSFence(ctx, text(policy, "metadata", "name"))
		if err != nil || current != nil || binding != nil {
			return errors.Join(err, errRustFSCopy)
		}
	}
	return nil
}

func (c client) rustFSStageMayContainIncompleteCopy(ctx context.Context, prep rustFSCopyPreflight) (bool, error) {
	raw, err := c.kubectl(ctx, nil, "get", "configmaps", "--namespace=longhorn-system", "--output=json",
		"--selector="+rustFSArchiveStage+"="+prep.StageID.UID)
	if err != nil {
		return false, err
	}
	archives, err := decodeList(raw)
	if err != nil {
		return false, err
	}
	mayContain := false
	for _, archive := range archives {
		old, err := readRustFSArchivedCopy(archive)
		if err != nil || old.StageID != prep.StageID || !sameRustFSStageStorage(old.Stage, prep.Stage) || old.Digest != "" {
			return false, errors.Join(err, errRustFSCopy)
		}
		mayContain = mayContain || old.Phase == "copy-requested"
	}
	return mayContain, nil
}

func sameRustFSStageStorage(a, b rustFSStageRecord) bool {
	return a.Original == b.Original && a.OriginalPV == b.OriginalPV && a.OriginalVolume == b.OriginalVolume &&
		a.Claim == b.Claim && a.PV == b.PV && a.Volume == b.Volume
}
