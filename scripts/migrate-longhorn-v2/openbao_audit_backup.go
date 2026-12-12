package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"time"
)

const backupOpenBaoAuditOperation = "backup-openbao-audit"

type openBaoAuditBackupRequest struct {
	Member, Confirmation string
}

func authorizeOpenBaoAuditBackup(getenv func(string) string) (openBaoAuditBackupRequest, error) {
	var zero openBaoAuditBackupRequest
	raw := getenv("LONGHORN_V2_CONFIRM")
	fields := strings.Split(raw, ":")
	if len(fields) != 3 || fields[0] != backupOpenBaoAuditOperation || !knownOpenBaoMember(fields[1]) ||
		!retentionDigest.MatchString(fields[2]) || getenv("LONGHORN_V2_OPERATION") != backupOpenBaoAuditOperation ||
		getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" {
		return zero, errOpenBaoAuditArchive
	}
	if err := authorizeWorkflow(getenv, raw); err != nil {
		return zero, err
	}
	return openBaoAuditBackupRequest{Member: fields[1], Confirmation: fields[2]}, nil
}

func (s openBaoAuditBackupSource) confirmation() (string, error) {
	data, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

func dispatchOpenBaoAuditBackup(ctx context.Context, c client) error {
	req, err := authorizeOpenBaoAuditBackup(os.Getenv)
	if err != nil {
		return err
	}
	return runOpenBaoAuditBackup(ctx, c, os.Getenv("GITHUB_RUN_ID"), os.Getenv("GITHUB_SHA"), req)
}

func runOpenBaoAuditBackup(ctx context.Context, c client, run, source string, req openBaoAuditBackupRequest) error {
	if c.context != "admin@prod" || sourceCurrent(ctx, c.run, source) != nil {
		return errOpenBaoAuditArchive
	}
	current, err := c.readOpenBaoAuditBackupSource(ctx, req.Member)
	if err != nil {
		return err
	}
	receipt, err := current.confirmation()
	if err != nil || receipt != req.Confirmation {
		return errOpenBaoAuditArchive
	}
	location, err := c.get(ctx, "backupstoragelocations.velero.io", "velero", "default", false)
	if err != nil || !recoveredNativeObject(location, "velero.io/v1", "BackupStorageLocation", "velero") ||
		text(location, "status", "phase") != "Available" {
		return errOpenBaoAuditArchive
	}
	generation, ok := nativeObservationUint(value(location, "metadata", "generation"))
	if !ok || generation == 0 {
		return errOpenBaoAuditArchive
	}
	backup, policy := openBaoAuditBackupAssets(req.Member, run)
	for _, asset := range []object{backup, policy} {
		valueObject(asset, "metadata")["annotations"] = object{openBaoAuditBackupOwner: source + ":" + req.Confirmation}
	}
	created, err := c.create(ctx, source, policy)
	if err != nil || !openBaoAuditPolicyMatches(created, policy) {
		return errOpenBaoAuditArchive
	}
	toArchive, err := c.readOpenBaoAuditBackupSource(ctx, req.Member)
	if err != nil || toArchive != current {
		return errOpenBaoAuditArchive
	}
	applied, err := c.create(ctx, source, backup)
	if err != nil || !openBaoAuditBackupMatches(applied, backup) {
		return errOpenBaoAuditArchive
	}
	if err := waitOpenBaoAuditBackup(ctx, c, backup, benchmarkIdentity(applied), current); err != nil {
		return err
	}
	observed, err := c.readOpenBaoAuditBackupSource(ctx, req.Member)
	if err != nil || observed != current {
		return errOpenBaoAuditArchive
	}
	present, err := c.get(ctx, "configmap", "velero", benchmarkIdentity(policy).Name, false)
	if err != nil || benchmarkIdentity(present) != benchmarkIdentity(created) || !openBaoAuditPolicyMatches(present, policy) {
		return errOpenBaoAuditArchive
	}
	boundLocation, err := c.get(ctx, "backupstoragelocations.velero.io", "velero", "default", false)
	finalGeneration, ok := nativeObservationUint(value(boundLocation, "metadata", "generation"))
	if err != nil || benchmarkIdentity(boundLocation) != benchmarkIdentity(location) || !ok || finalGeneration != generation ||
		text(boundLocation, "status", "phase") != "Available" || sourceCurrent(ctx, c.run, source) != nil {
		return errOpenBaoAuditArchive
	}
	fmt.Println("OPENBAO_AUDIT_BACKUP=VERIFIED transfers=1 parent=COMPLETED source=UNCHANGED replay=PENDING")
	return nil
}

func openBaoAuditBackupMatches(current, wanted object) bool {
	if !recoveredNativeObject(current, "velero.io/v1", "Backup", "velero") || !openBaoAuditBackupOwnerMatches(current, wanted) {
		return false
	}
	for field, expected := range valueObject(wanted, "spec") {
		if !reflect.DeepEqual(value(current, "spec", field), expected) {
			return false
		}
	}
	for _, field := range []string{"hooks", "orLabelSelectors", "orderedResources", "volumeSnapshotLocations", "datamover",
		"includedClusterScopedResources", "includedNamespaceScopedResources"} {
		if value(current, "spec", field) != nil {
			return false
		}
	}
	return true
}

func openBaoAuditPolicyMatches(current, wanted object) bool {
	return recoveredNativeObject(current, "v1", "ConfigMap", "velero") && openBaoAuditBackupOwnerMatches(current, wanted) &&
		value(current, "immutable") == true && reflect.DeepEqual(value(current, "data"), value(wanted, "data")) &&
		value(current, "binaryData") == nil
}

func openBaoAuditBackupOwnerMatches(current, wanted object) bool {
	return text(current, "metadata", "name") == text(wanted, "metadata", "name") &&
		text(current, "metadata", "labels", openBaoAuditBackupOwner) == text(wanted, "metadata", "labels", openBaoAuditBackupOwner) &&
		text(current, "metadata", "annotations", openBaoAuditBackupOwner) == text(wanted, "metadata", "annotations", openBaoAuditBackupOwner)
}

func waitOpenBaoAuditBackup(ctx context.Context, c client, wanted object, identity benchmarkResource, current openBaoAuditBackupSource) error {
	return waitReadyWithin(ctx, 70*time.Minute, func(ctx context.Context) error {
		backup, err := c.get(ctx, "backups.velero.io", "velero", identity.Name, false)
		if err != nil || benchmarkIdentity(backup) != identity || !openBaoAuditBackupMatches(backup, wanted) {
			return errors.Join(errReadinessTerminal, errOpenBaoAuditArchive)
		}
		switch text(backup, "status", "phase") {
		case "Failed", "FailedValidation", "PartiallyFailed", "Deleting":
			return errors.Join(errReadinessTerminal, errOpenBaoAuditArchive)
		case "Completed":
		default:
			return errOpenBaoAuditArchive
		}
		transfers, err := c.list(ctx, "podvolumebackups.velero.io", "velero")
		if err != nil {
			return err
		}
		attached := openBaoAuditBackupTransfers(backup, transfers)
		if cleanVeleroResult(backup) != nil || len(attached) != 1 {
			return errors.Join(errReadinessTerminal, errOpenBaoAuditArchive)
		}
		proof, err := selectOpenBaoAuditSnapshot(current.Audit.Claim, current.Pod.Name, backup, attached, time.Now())
		if err != nil || proof.Pod != current.Pod {
			return errors.Join(errReadinessTerminal, errOpenBaoAuditArchive)
		}
		return nil
	})
}
