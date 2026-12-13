package main

import (
	"context"
	"fmt"
	"os"
	"strings"
)

const rustFSReplayRecoveryOperation = "recover-rustfs-v2-replay"

type rustFSReplayRecovery struct {
	Run, Source, Confirmation string
}

func authorizeRustFSReplayRecovery(getenv func(string) string) (rustFSReplayRecovery, error) {
	raw := getenv("LONGHORN_V2_CONFIRM")
	fields := strings.Split(raw, ":")
	if len(fields) != 4 || fields[0] != rustFSReplayRecoveryOperation || !validBenchmarkOwner(fields[1], fields[2]) ||
		fields[1] == getenv("GITHUB_RUN_ID") || !retentionDigest.MatchString(fields[3]) ||
		getenv("LONGHORN_V2_OPERATION") != rustFSReplayRecoveryOperation ||
		getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" {
		return rustFSReplayRecovery{}, errRustFSReplayScope
	}
	if err := authorizeWorkflow(getenv, raw); err != nil {
		return rustFSReplayRecovery{}, err
	}
	return rustFSReplayRecovery{Run: fields[1], Source: fields[2], Confirmation: fields[3]}, nil
}

func (c client) readInterruptedRustFSReplay(ctx context.Context, request rustFSReplayRecovery) (rustFSReplayJournal, error) {
	var zero rustFSReplayJournal
	if c.context != "admin@prod" || !validBenchmarkOwner(request.Run, request.Source) || !retentionDigest.MatchString(request.Confirmation) {
		return zero, errRustFSReplayScope
	}
	prior, err := previousMigrationRun(ctx, c, request.Run, request.Source)
	if err != nil || value(prior, "workflow_id") != float64(401122310) ||
		text(prior, "path") != ".github/workflows/prepare-longhorn-v2-node.yaml" {
		return zero, errRustFSReplayScope
	}
	switch text(prior, "conclusion") {
	case "failure", "cancelled", "timed_out":
	default:
		return zero, errRustFSReplayScope
	}
	name := rustFSReplayNamespacePrefix + request.Run
	cm, err := c.get(ctx, "configmap", rustFSReplayJournalNamespace, name, false)
	if err != nil {
		return zero, err
	}
	id := benchmarkIdentity(cm)
	record, err := rustFSReadReplayJournal(cm, id)
	if err != nil || record.Run != request.Run || record.Source != request.Source ||
		record.Confirmation != request.Confirmation || !record.Compared {
		return zero, errRustFSReplayScope
	}
	journal := rustFSReplayJournal{identity: id, record: record}
	observed, err := journal.readback(ctx, c)
	if err != nil || text(observed, "metadata", "resourceVersion") != text(cm, "metadata", "resourceVersion") {
		return zero, errRustFSReplayScope
	}
	return journal, nil
}

func recoverRustFSReplayRetirement(ctx context.Context, c client) error {
	request, err := authorizeRustFSReplayRecovery(os.Getenv)
	if err != nil {
		return err
	}
	run, source, digest := os.Getenv("GITHUB_RUN_ID"), os.Getenv("GITHUB_SHA"), os.Getenv("LONGHORN_RUSTFS_REPLAY_DIGEST")
	if c.verifyStorageMigrationRelease(ctx, digest) != nil || sourceCurrent(ctx, c.run, source) != nil {
		return errRustFSReplayScope
	}
	journal, err := c.readInterruptedRustFSReplay(ctx, request)
	if err != nil {
		return err
	}
	record := journal.record
	storage, err := (temporaryV2Activation{c: c, source: source, owner: run, pools: c.inventoryPools}).observeRecoveryStorage(ctx, nil)
	if err != nil {
		return err
	}
	serving, err := c.readRustFSV2Replay(ctx, record.CutoverRun, record.Observation.Archive.Backup, storage.Disks)
	if err != nil || serving.CopyJournal != record.Observation.CopyJournal ||
		serving.Claim != record.Observation.Claim || serving.Archive != record.Observation.Archive {
		return errRustFSReplayScope
	}
	if !record.Retired {
		helper := "docker.io/velero/velero@sha256:" + record.HelperDigest
		assets, err := rustFSReplayAssets(record.Run, record.Observation.Archive, helper)
		if err != nil {
			return err
		}
		policy, _, err := rustFSReplayFence(record.Run, record.Observation.Archive, helper, record.Executor)
		if err != nil {
			return err
		}
		plan := rustFSReplayPlan{Source: record.Observation, Storage: storage, Assets: assets, Policy: policy}
		if err := journal.retire(ctx, c, source, request.Run, plan); err != nil {
			return err
		}
	}
	if c.verifyStorageMigrationRelease(ctx, digest) != nil || sourceCurrent(ctx, c.run, source) != nil ||
		c.verifyReplayScopeClear(ctx, rustFSReplayNamespacePrefix, rustFSReplayOwner) != nil {
		return errRustFSReplayScope
	}
	fmt.Println("RUSTFS_V2_REPLAY_RETIREMENT=VERIFIED comparison=PREVIOUSLY_MATCHED scratch=RETIRED original=DETACHED_RETAINED")
	return nil
}
