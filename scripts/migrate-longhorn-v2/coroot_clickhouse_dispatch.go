package main

import (
	"context"
	"errors"
	"strconv"
	"strings"
)

const (
	corootClickHouseCutoverOperation  = "migrate-coroot-clickhouse-v2"
	corootClickHouseResumeOperation   = "resume-coroot-clickhouse-v2"
	corootClickHouseRollbackOperation = "rollback-coroot-clickhouse-v2"
)

type corootClickHouseCutoverInput struct {
	Ordinal                                      int
	Confirmation, Prior                          string
	RuntimeSource, DispatchSource, AppliedDigest string
}

func authorizeCorootClickHouseCutover(getenv func(string) string) (corootClickHouseCutoverInput, error) {
	var none corootClickHouseCutoverInput
	operation, confirmation := getenv("LONGHORN_V2_OPERATION"), getenv("LONGHORN_V2_CONFIRM")
	args := strings.Split(confirmation, ":")
	length := 3
	switch operation {
	case corootClickHouseCutoverOperation:
	case corootClickHouseResumeOperation, corootClickHouseRollbackOperation:
		length = 4
	default:
		return none, errCorootClickHouseCutover
	}
	if getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" ||
		len(args) != length || args[0] != operation || !retentionDigest.MatchString(args[2]) {
		return none, errCorootClickHouseCutover
	}
	ordinal, err := strconv.Atoi(args[1])
	if err != nil || ordinal < 0 || ordinal > 1 || strconv.Itoa(ordinal) != args[1] {
		return none, errCorootClickHouseCutover
	}
	input := corootClickHouseCutoverInput{Ordinal: ordinal, Confirmation: args[2]}
	if length == 4 {
		input.Prior = args[3]
		if !benchmarkRunPattern.MatchString(input.Prior) || input.Prior == getenv("GITHUB_RUN_ID") {
			return none, errCorootClickHouseCutover
		}
	}
	if err := authorizeWorkflow(getenv, confirmation); err != nil {
		return none, err
	}
	input.RuntimeSource = getenv("GITHUB_SHA")
	if operation == corootClickHouseResumeOperation {
		input.RuntimeSource = getenv("LONGHORN_CLICKHOUSE_RESUME_SOURCE")
		input.AppliedDigest = getenv("LONGHORN_CLICKHOUSE_RESUME_DIGEST")
		if !validBenchmarkOwner(getenv("GITHUB_RUN_ID"), input.RuntimeSource) || !validFleetDMAppliedDigest(input.AppliedDigest) {
			return none, errCorootClickHouseCutover
		}
		if input.RuntimeSource != getenv("GITHUB_SHA") {
			input.DispatchSource = getenv("GITHUB_SHA")
		}
	}
	return input, nil
}

func dispatchCorootClickHouseCutover(ctx context.Context, c client, getenv func(string) string) (corootClickHouseCutoverRecord, error) {
	var none corootClickHouseCutoverRecord
	input, err := authorizeCorootClickHouseCutover(getenv)
	token := getenv("HCLOUD_TOKEN")
	if err != nil || c.context != "admin@prod" || token == "" {
		return none, errors.Join(err, errCorootClickHouseCutover)
	}
	c.readProviderVolume = func(ctx context.Context, handle string) (object, error) {
		return readOpenBaoProviderVolume(ctx, nil, token, handle)
	}
	run, source := getenv("GITHUB_RUN_ID"), input.RuntimeSource
	operation := getenv("LONGHORN_V2_OPERATION")
	if operation == corootClickHouseRollbackOperation {
		return rollBackCorootClickHouseBeforeClaimRelease(ctx, c, run, input)
	}
	if operation == corootClickHouseResumeOperation {
		if err := c.verifyStorageMigrationRelease(ctx, input.AppliedDigest); err != nil {
			return none, err
		}
	}
	activation := temporaryV2Activation{c: c, source: source, owner: run, pools: c.inventoryPools}
	capacity, err := activation.observeRecoveryStorage(ctx, nil)
	if err != nil {
		return none, err
	}
	if operation == corootClickHouseResumeOperation {
		return resumeCorootClickHouseCutover(ctx, c, run, input, capacity.Disks)
	}
	return runFirstCorootClickHouseCutover(ctx, c, run, source, input.Ordinal, input.Confirmation, capacity.Disks)
}
