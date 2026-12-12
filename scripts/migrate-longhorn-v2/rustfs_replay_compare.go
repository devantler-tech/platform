package main

import (
	"context"
	"errors"
	"strconv"
	"time"
)

func (j *rustFSReplayJournal) compare(ctx context.Context, c client, plan rustFSReplayPlan) error {
	record := j.record
	if record.Compared || record.resource("transfer").UID == "" || record.Observation != plan.Source ||
		record.resource("volume").UID == "" {
		return errRustFSReplayScope
	}
	if err := j.proveAdmission(ctx, c, plan); err != nil {
		return err
	}
	credentials, err := newRustFSReplayCredentialSecret(record.Run)
	if err != nil {
		return err
	}
	if err := j.create(ctx, c, rustFSReplayAsset{"credential", "secret", credentials}); err != nil {
		return err
	}
	reader := rustFSReplayApplication(record.Run)
	if err := j.create(ctx, c, rustFSReplayAsset{"reader", "pod", reader}); err != nil {
		return err
	}
	receipt := j.record.resource("reader")
	if err := waitReadyWithin(ctx, 10*time.Minute, func(ctx context.Context) error {
		pod, err := c.get(ctx, "pod", receipt.Namespace, receipt.Name, false)
		phase := text(pod, "status", "phase")
		if err != nil || benchmarkIdentity(pod) != receipt || phase == "Failed" || phase == "Succeeded" {
			return errors.Join(errReadinessTerminal, errRustFSReplayScope)
		}
		return j.verifyReader(ctx, c, plan)
	}); err != nil {
		return err
	}
	witness, err := c.rustFSReplayObjectWitness(ctx, record.Run, receipt, j.record.resource("credential"))
	if err != nil || witness != record.Observation.ObjectWitness {
		return errRustFSReplayScope
	}
	if err := j.verifyReader(ctx, c, plan); err != nil {
		return err
	}
	after, err := c.rustFSReplayObjectWitness(ctx, record.Run, receipt, j.record.resource("credential"))
	if err != nil || after != witness {
		return errRustFSReplayScope
	}
	production, confirmation, err := c.observeRustFSV2Replay(ctx, record.Run, record.Source, record.CutoverRun)
	if err != nil || production != record.Observation || confirmation != record.Confirmation {
		return errRustFSReplayScope
	}
	next := j.record
	next.Compared = true
	return j.save(ctx, c, next)
}

func (j rustFSReplayJournal) verifyReader(ctx context.Context, c client, plan rustFSReplayPlan) error {
	record := j.record
	reader, err := c.readRustFSReplayApplication(ctx, record.Run, record.resource("reader"))
	if err != nil {
		return err
	}
	helper := "docker.io/velero/velero@sha256:" + record.HelperDigest
	claimID := record.resource("claim")
	transfer, err := c.rustFSReadCompletedReplay(ctx, record.Run, helper, record.Observation.Archive,
		plan.Assets, record.resource("restore"), record.resource("transfer-pod"), claimID)
	if err != nil || transfer != record.resource("transfer") {
		return errRustFSReplayScope
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", claimID.Namespace, claimID.Name, false)
	if err != nil || benchmarkIdentity(claim) != claimID {
		return errRustFSReplayScope
	}
	size := text(plan.Assets.claim, "spec", "resources", "requests", "storage")
	pv, vol, err := readQualifiedV2Attachment(ctx, c, claim, text(reader, "spec", "nodeName"), claimID.Namespace,
		size, strconv.FormatUint(providerVolumeBytes(size), 10), plan.Storage.Disks, errRustFSReplayScope)
	if err != nil || pv != record.resource("pv") || vol != record.resource("volume") {
		return errRustFSReplayScope
	}
	return nil
}
