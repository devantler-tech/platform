package main

import (
	"context"
	"errors"
	"regexp"
	"time"
)

const signInCopyOperation = "copy-codex-sign-in-v2"

var signInCopyConfirmation = regexp.MustCompile(`^copy-codex-sign-in-v2:([a-f0-9]{64}):(prod-worker-[123])$`)

func authorizeSignInCopy(getenv func(string) string) (string, string, error) {
	confirm := getenv("LONGHORN_V2_CONFIRM")
	fields := signInCopyConfirmation.FindStringSubmatch(confirm)
	if getenv("LONGHORN_V2_OPERATION") != signInCopyOperation || getenv("LONGHORN_V2_NODE") != "" ||
		getenv("LONGHORN_V2_DATABASE") != "" || len(fields) != 3 {
		return "", "", errSignInCopySource
	}
	return fields[1], fields[2], authorizeWorkflow(getenv, confirm)
}

func runSignInCopy(ctx context.Context, c client, record signInCopyRecord) error {
	if c.context != "admin@prod" || !validBenchmarkOwner(record.Run, record.Source) ||
		!retentionDigest.MatchString(record.Confirmation) ||
		!signInCopyConfirmation.MatchString(signInCopyOperation+":"+record.Confirmation+":"+record.Node) {
		return errSignInCopyJournal
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	if err := sourceCurrent(ctx, c.run, record.Source); err != nil {
		return err
	}
	stored, err := readSignInCopyJournal(ctx, c)
	if err != nil {
		return err
	}
	if stored.record.Phase == "copy-verified" || stored.record.Phase == "original-only-fence-requested" {
		return stored.resumeVerifiedCopy(ctx, record)
	}
	retry := retryableSignInCopyPhase(stored.record.Phase)
	if retry {
		if err := stored.prepareCopyRetry(ctx, record); err != nil {
			return err
		}
	}
	if err := observeSignInCopyQuiescence(ctx, c); err != nil {
		return err
	}
	original, err := observeSignInCopySource(ctx, c, record.Confirmation)
	if err != nil {
		return err
	}
	cron, err := c.get(ctx, "cronjob", signInCopyNamespace, signInCopyNamespace, false)
	if err != nil {
		return err
	}
	generation, err := signInCopyGeneration(cron)
	if err != nil || !recoveredNativeObject(cron, "batch/v1", "CronJob", signInCopyNamespace) ||
		value(cron, "spec", "suspend") != true {
		return errors.Join(err, errSignInCopyQuiescence)
	}
	target, err := c.get(ctx, "persistentvolumeclaim", signInCopyNamespace, signInCopyTarget, true)
	if err != nil || target != nil && (!retry || benchmarkIdentity(target) != stored.record.Target) {
		return errors.Join(err, errSignInCopyJournal)
	}
	if err := verifyLonghornV2RetainClass(ctx, c); err != nil {
		return err
	}
	if err := verifyKeeperCopyHostname(ctx, c, record.Node); err != nil {
		return err
	}
	size := signInCopySize
	var reservation *string
	if target == nil || text(target, "spec", "volumeName") == "" {
		reservation = &size
	}
	activation := temporaryV2Activation{c: c, source: record.Source, owner: record.Run, pools: c.inventoryPools}
	capacity, err := activation.observeRecoveryStorage(ctx, reservation)
	if err != nil {
		return err
	}
	executor, err := corootKeeperFenceUser(ctx, c)
	if err != nil {
		return err
	}
	roster, err := observeBenchmarkAPIServers(ctx, c)
	if err != nil {
		return err
	}
	record.Original, record.Generation, record.Phase = original, generation, "qualified"
	journal := stored
	if !retry {
		journal, err = openSignInCopyJournal(ctx, c, record)
		if err != nil {
			return err
		}
	}
	policy, err := journal.installCopyFence(ctx, executor)
	if err != nil {
		return err
	}
	spec := signInCopyPod(journal.record.Run, journal.record.Source, record.Node, generation)
	epoch, err := journal.proveCopyFence(ctx, policy, spec, roster)
	if err != nil {
		return err
	}
	if err := journal.recheckOriginal(ctx, cron); err != nil {
		return err
	}
	return journal.copyRetainedSource(ctx, spec, policy, roster, epoch, capacity.Disks)
}

func (j signInCopyJournal) recheckOriginal(ctx context.Context, expectedCron object) error {
	if err := observeSignInCopyQuiescence(ctx, j.c); err != nil {
		return err
	}
	original, err := observeSignInCopySource(ctx, j.c, j.record.Confirmation)
	if err != nil || original != j.record.Original {
		return errors.Join(err, errSignInCopySource)
	}
	cron, err := j.c.get(ctx, "cronjob", signInCopyNamespace, signInCopyNamespace, false)
	if err != nil || benchmarkIdentity(cron) != benchmarkIdentity(expectedCron) ||
		text(cron, "metadata", "resourceVersion") != text(expectedCron, "metadata", "resourceVersion") ||
		value(cron, "spec", "suspend") != true {
		return errors.Join(err, errSignInCopyQuiescence)
	}
	return nil
}
