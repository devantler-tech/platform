package main

import (
	"context"
	"fmt"
	"os"
)

func dispatchRustFSReplay(ctx context.Context, c client, operation string) error {
	request, err := authorizeRustFSReplay(os.Getenv, operation)
	if err != nil {
		return err
	}
	run, source := os.Getenv("GITHUB_RUN_ID"), os.Getenv("GITHUB_SHA")
	digest := os.Getenv("LONGHORN_RUSTFS_REPLAY_DIGEST")
	if c.verifyStorageMigrationRelease(ctx, digest) != nil {
		return errRustFSReplayScope
	}
	if operation == rustFSReplayObserveOperation {
		_, confirmation, err := c.observeRustFSV2Replay(ctx, run, source, request.CutoverRun)
		if err != nil || c.verifyStorageMigrationRelease(ctx, digest) != nil {
			return errRustFSReplayScope
		}
		fmt.Printf("RUSTFS_V2_REPLAY_SCOPE=VERIFIED confirmation=%s:%s:%s writes=0\n",
			rustFSReplayOperation, request.CutoverRun, confirmation)
		return nil
	}
	plan, err := c.prepareRustFSReplay(ctx, run, source, digest, request)
	if err != nil {
		return fmt.Errorf("qualify the isolated RustFS replay: %w", err)
	}
	journal, err := createRustFSReplayJournal(ctx, c, rustFSReplayRecord{
		Run: run, Source: source, CutoverRun: request.CutoverRun, Confirmation: request.Confirmation,
		Executor: plan.Executor, HelperDigest: plan.Runtime.Digest, Observation: plan.Source,
		Resources: []rustFSReplayResource{},
	})
	if err != nil {
		return fmt.Errorf("record the isolated RustFS replay: %w", err)
	}
	if err := journal.install(ctx, c, plan); err != nil {
		return fmt.Errorf("isolate the RustFS replay namespace: %w", err)
	}
	if err := journal.restore(ctx, c, plan); err != nil {
		return fmt.Errorf("restore the RustFS offsite backup: %w", err)
	}
	if err := journal.compare(ctx, c, plan); err != nil {
		return fmt.Errorf("verify the restored RustFS objects: %w", err)
	}
	if err := journal.retire(ctx, c, source, "", plan); err != nil {
		return fmt.Errorf("retire disposable RustFS replay storage: %w", err)
	}
	if c.verifyStorageMigrationRelease(ctx, digest) != nil ||
		c.verifyReplayScopeClear(ctx, rustFSReplayNamespacePrefix, rustFSReplayOwner) != nil {
		return errRustFSReplayScope
	}
	fmt.Println("RUSTFS_V2_OFFSITE_REPLAY=VERIFIED authenticatedObjectRead=MATCHED replicaDomains=3 scratch=RETIRED original=DETACHED_RETAINED")
	return nil
}
