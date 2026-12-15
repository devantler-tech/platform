package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/devantler-tech/platform/internal/namespaceinventory"
)

const (
	observeKubescapeResumeOperation = "observe-kubescape-offsite-resume"
	resumeKubescapeReplayOperation  = namespaceinventory.KubescapeResumeOperation
)

func authorizeKubescapeReplayResume(getenv func(string) string) (string, string, error) {
	operation, raw := getenv("LONGHORN_V2_OPERATION"), getenv("LONGHORN_V2_CONFIRM")
	fields := strings.Split(raw, ":")
	if (operation != observeKubescapeResumeOperation && operation != resumeKubescapeReplayOperation) ||
		len(fields) < 2 || fields[0] != operation || !validCanonicalRunID(fields[1]) || fields[1] == getenv("GITHUB_RUN_ID") ||
		!validCanonicalRunID(getenv("GITHUB_RUN_ID")) || getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" {
		return "", "", errKubescapeReplayJournal
	}
	var digest string
	if operation == resumeKubescapeReplayOperation {
		if len(fields) != 3 || !retentionDigest.MatchString(fields[2]) {
			return "", "", errKubescapeReplayJournal
		}
		digest = fields[2]
	} else if len(fields) != 2 {
		return "", "", errKubescapeReplayJournal
	}
	return fields[1], digest, authorizeWorkflow(getenv, raw)
}

func readInterruptedKubescapeReplay(ctx context.Context, c client, run string) (kubescapeReplayJournal, error) {
	var zero kubescapeReplayJournal
	if c.context != "admin@prod" || !validCanonicalRunID(run) {
		return zero, errKubescapeReplayJournal
	}
	cm, err := c.get(ctx, "configmap", kubescapeReplayJournalNamespace, kubescapeReplayJournalPrefix+run, false)
	if err != nil {
		return zero, err
	}
	j, err := decodeKubescapeReplayJournal(cm)
	if err != nil || j.Record.Request.Run != run || j.Record.Retirement == kubescapeReplayRetired {
		return zero, errKubescapeReplayJournal
	}
	if err := j.verifyStoppedExecutors(ctx, c); err != nil {
		return zero, err
	}
	if _, err := j.readback(ctx, c); err != nil {
		return zero, err
	}
	return j, nil
}

func (j kubescapeReplayJournal) verifyStoppedExecutors(ctx context.Context, c client) error {
	if err := requireStoppedKubescapeReplayRun(ctx, c, j.Record.Request.Run, j.Record.Request.Source); err != nil {
		return err
	}
	if prior := j.Record.Recovery; prior != nil {
		return requireStoppedKubescapeReplayRun(ctx, c, prior.Run, prior.Source)
	}
	return nil
}

func requireStoppedKubescapeReplayRun(ctx context.Context, c client, run, source string) error {
	prior, err := readFinishedMigrationRun(ctx, c, run, source)
	if err != nil || prior.Attempt != 1 {
		return errKubescapeReplayJournal
	}
	switch prior.Conclusion {
	case "failure", "cancelled", "timed_out":
		return nil
	default:
		return errKubescapeReplayJournal
	}
}

func (j kubescapeReplayJournal) resumeConfirmation(source, digest string, pending kubescapePendingAsset) (string, error) {
	if !benchmarkSourcePattern.MatchString(source) || !validFleetDMAppliedDigest(digest) || pending.Role != j.Record.Pending {
		return "", errKubescapeReplayJournal
	}
	return keeperTemplateSHA(struct {
		ID                     benchmarkResource
		Record                 kubescapeReplayRecord
		Source, PlatformDigest string
		Pending                kubescapePendingAsset
	}{j.ID, j.Record, source, digest, pending})
}

func (j *kubescapeReplayJournal) claimKubescapeReplayResume(ctx context.Context, c client, next kubescapeReplayExecution) error {
	if c.context != "admin@prod" || !validBenchmarkOwner(next.Run, next.Source) || next.JournalUID != j.ID.UID ||
		next.Run == j.Record.Request.Run || j.Record.Recovery != nil && next.Run == j.Record.Recovery.Run ||
		j.Record.Retirement == kubescapeReplayRetired {
		return errKubescapeReplayJournal
	}
	if err := j.verifyStoppedExecutors(ctx, c); err != nil {
		return err
	}
	record := j.Record
	record.Recovery = &next
	if err := j.writeRecord(ctx, c, next.Source, record); err != nil {
		return err
	}
	j.recoverer = next
	return nil
}

func dispatchKubescapeReplayResume(ctx context.Context, getenv func(string) string, pools map[string]migrationPool) error {
	run, confirmation, err := authorizeKubescapeReplayResume(getenv)
	if err != nil {
		return err
	}
	reader := client{context: "admin@prod", run: kubescapeReplayReadCommand}
	source, digest := getenv("GITHUB_SHA"), getenv("LONGHORN_KUBESCAPE_PLATFORM_DIGEST")
	if err := reader.verifyStorageMigrationRelease(ctx, digest); err != nil {
		return err
	}
	j, err := readInterruptedKubescapeReplay(ctx, reader, run)
	if err != nil {
		return err
	}
	if err := reader.verifyKubescapeReplayArchive(ctx, j.Record.Archive); err != nil {
		return err
	}
	pending, err := j.observePendingKubescapeAsset(ctx, reader.context)
	if err != nil {
		return err
	}
	verified, err := j.resumeConfirmation(source, digest, pending)
	if err != nil || sourceCurrent(ctx, reader.run, source) != nil {
		return errKubescapeReplayJournal
	}
	if confirmation == "" {
		fmt.Printf("KUBESCAPE_ARCHIVE_RESUME=OBSERVED confirmation=%s:%s:%s writes=0\n", resumeKubescapeReplayOperation, run, verified)
		return nil
	}
	if confirmation != verified {
		return errKubescapeReplayJournal
	}
	executor := kubescapeReplayExecution{Run: getenv("GITHUB_RUN_ID"), Source: source, PlatformDigest: digest, JournalUID: j.ID.UID}
	c := client{context: "admin@prod", run: execute, inventoryPools: pools}
	if err := j.claimKubescapeReplayResume(ctx, c, executor); err != nil {
		return err
	}
	if err := j.resumeKubescapeSetup(ctx, c, pending); err != nil {
		return err
	}
	if j.Record.Result == nil {
		if err := j.recordRestoreProof(ctx, c); err != nil {
			return err
		}
	}
	if err := j.retireKubescapeReplayStorage(ctx, c); err != nil {
		return err
	}
	if err := j.retireKubescapeReplayControls(ctx, c); err != nil {
		return err
	}
	fmt.Println("KUBESCAPE_ARCHIVE_RESUME=VERIFIED engine=v2 scratch=RETIRED servingVolume=RETAINED")
	return nil
}
