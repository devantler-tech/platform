package main

import (
	"context"
	"strings"
	"time"
)

func (c client) readOpenBaoAuditReplaySnapshot(ctx context.Context, member, backupRun string, current openBaoAuditSource, now time.Time) (openBaoAuditSnapshot, error) {
	var zero openBaoAuditSnapshot
	if !knownOpenBaoMember(member) || !validCanonicalRunID(backupRun) ||
		!stageResourceMatches(current.Claim, "audit-"+member, openBaoNamespace) {
		return zero, errOpenBaoAuditArchive
	}
	wantedBackup, wantedPolicy := openBaoAuditBackupAssets(member, backupRun)
	name := text(wantedBackup, "metadata", "name")
	backup, err := c.get(ctx, "backups.velero.io", "velero", name, false)
	if err != nil || cleanVeleroResult(backup) != nil {
		return zero, errOpenBaoAuditArchive
	}
	owner := text(backup, "metadata", "annotations", openBaoAuditBackupOwner)
	source, scope, known := strings.Cut(owner, ":")
	if !known || !validBenchmarkOwner(backupRun, source) || !retentionDigest.MatchString(scope) {
		return zero, errOpenBaoAuditArchive
	}
	prior, err := readFinishedMigrationRun(ctx, c, backupRun, source)
	if err != nil || prior.Attempt != 1 || prior.Conclusion != "success" ||
		prior.Path != ".github/workflows/prepare-longhorn-v2-node.yaml" {
		return zero, errOpenBaoAuditArchive
	}
	for _, asset := range []object{wantedBackup, wantedPolicy} {
		valueObject(asset, "metadata")["annotations"] = object{openBaoAuditBackupOwner: owner}
	}
	policy, err := c.get(ctx, "configmap", "velero", name, false)
	if err != nil || !openBaoAuditPolicyMatches(policy, wantedPolicy) || !openBaoAuditBackupMatches(backup, wantedBackup) {
		return zero, errOpenBaoAuditArchive
	}
	location, err := c.get(ctx, "backupstoragelocations.velero.io", "velero", "default", false)
	if err != nil || !recoveredNativeObject(location, "velero.io/v1", "BackupStorageLocation", "velero") ||
		text(location, "status", "phase") != "Available" {
		return zero, errOpenBaoAuditArchive
	}
	transfers, err := c.list(ctx, "podvolumebackups.velero.io", "velero")
	if err != nil || !recoveredStorageInventory(transfers, "velero.io/v1", "PodVolumeBackup", "velero") {
		return zero, errOpenBaoAuditArchive
	}
	owned := openBaoAuditBackupTransfers(backup, transfers)
	if len(owned) != 1 {
		return zero, errOpenBaoAuditArchive
	}
	qualified, err := selectOpenBaoAuditSnapshot(current.Claim, member, backup, owned, now)
	if err != nil || !qualified.Expires.After(now.Add(2*time.Hour)) {
		return zero, errOpenBaoAuditArchive
	}
	return qualified, nil
}
