package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

const replayOpenBaoAuditOperation = "replay-openbao-audit"

type openBaoAuditReplayRequest struct {
	Member, BackupRun, Confirmation string
}

func authorizeOpenBaoAuditReplay(getenv func(string) string) (openBaoAuditReplayRequest, error) {
	raw := getenv("LONGHORN_V2_CONFIRM")
	fields := strings.Split(raw, ":")
	if len(fields) != 4 || fields[0] != replayOpenBaoAuditOperation || !knownOpenBaoMember(fields[1]) ||
		!validCanonicalRunID(fields[2]) || fields[2] == getenv("GITHUB_RUN_ID") || !retentionDigest.MatchString(fields[3]) ||
		getenv("LONGHORN_V2_OPERATION") != replayOpenBaoAuditOperation ||
		getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" {
		return openBaoAuditReplayRequest{}, errOpenBaoAuditArchive
	}
	if err := authorizeWorkflow(getenv, raw); err != nil {
		return openBaoAuditReplayRequest{}, err
	}
	return openBaoAuditReplayRequest{Member: fields[1], BackupRun: fields[2], Confirmation: fields[3]}, nil
}

type openBaoAuditReplaySource struct {
	Original openBaoAuditOriginal
	Snapshot openBaoAuditSnapshot
}

func (s openBaoAuditReplaySource) confirmation() (string, error) {
	data, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

func (c client) readOpenBaoAuditReplaySource(ctx context.Context, member, backupRun string, now time.Time) (openBaoAuditReplaySource, error) {
	original, err := c.readOpenBaoAuditOriginal(ctx, member)
	if err != nil {
		return openBaoAuditReplaySource{}, err
	}
	snapshot, err := c.readOpenBaoAuditReplaySnapshot(ctx, member, backupRun, original.Serving, now)
	if err != nil {
		return openBaoAuditReplaySource{}, err
	}
	current, err := c.readOpenBaoAuditOriginal(ctx, member)
	if err != nil || current != original {
		return openBaoAuditReplaySource{}, errOpenBaoAuditArchive
	}
	return openBaoAuditReplaySource{Original: original, Snapshot: snapshot}, nil
}
