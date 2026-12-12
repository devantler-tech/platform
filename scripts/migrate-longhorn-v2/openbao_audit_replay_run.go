package main

import (
	"context"
	"fmt"
	"os"
	"time"
)

func dispatchOpenBaoAuditReplay(ctx context.Context, c client) error {
	request, err := authorizeOpenBaoAuditReplay(os.Getenv)
	if err != nil {
		return err
	}
	run, source := os.Getenv("GITHUB_RUN_ID"), os.Getenv("GITHUB_SHA")
	plan, err := prepareOpenBaoAuditReplay(ctx, c, run, source, request, time.Now().UTC())
	if err != nil {
		return err
	}
	journal, err := createOpenBaoAuditReplayJournal(ctx, c, openBaoAuditReplayRecord{
		Run: run, Source: source, Executor: plan.Executor, HelperDigest: plan.Runtime.Digest,
		Confirmation: request.Confirmation, Evidence: plan.Source, Assets: openBaoAuditReplayAssets{},
	})
	if err != nil {
		return fmt.Errorf("reserve the audit replay: %w", err)
	}
	if err := journal.installRestoreAssets(ctx, c, plan); err != nil {
		return fmt.Errorf("prepare isolated audit restore: %w", err)
	}
	restored, err := journal.restoreAuditSnapshot(ctx, c, plan)
	if err != nil {
		return fmt.Errorf("replay the audit archive: %w", err)
	}
	if err := journal.compareRestoration(ctx, c, plan, restored); err != nil {
		return fmt.Errorf("compare the restored audit data: %w", err)
	}
	if err := journal.returnAuditOriginal(ctx, c, plan); err != nil {
		return fmt.Errorf("return the retained original: %w", err)
	}
	if err := journal.retireAuditScratch(ctx, c, plan, restored); err != nil {
		return fmt.Errorf("retire the V2 replay scratch: %w", err)
	}
	if err := journal.finalizeAuditReplay(ctx, c, plan); err != nil {
		return fmt.Errorf("finish the isolated audit replay: %w", err)
	}
	fmt.Printf("OPENBAO_AUDIT_REPLAY=COMPLETE member=%s backupRun=%s original=DETACHED_RETAINED scratch=RETIRED\n", request.Member, request.BackupRun)
	return nil
}
