package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
)

const observeOpenBaoAuditBackupOperation = "observe-openbao-audit-backup"

func authorizeOpenBaoAuditBackupObservation(getenv func(string) string) (string, error) {
	raw := getenv("LONGHORN_V2_CONFIRM")
	member, ok := strings.CutPrefix(raw, observeOpenBaoAuditBackupOperation+":")
	if !ok || !knownOpenBaoMember(member) || getenv("LONGHORN_V2_OPERATION") != observeOpenBaoAuditBackupOperation ||
		getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" {
		return "", errOpenBaoAuditArchive
	}
	if err := authorizeWorkflow(getenv, raw); err != nil {
		return "", err
	}
	return member, nil
}

func openBaoAuditBackupReadAllowed(program string, args ...string) bool {
	if program == "git" {
		return inventoryReadAllowed(program, args...)
	}
	if program != "kubectl" || len(args) < 6 ||
		!slices.Equal(args[:3], []string{"--context=admin@prod", "--request-timeout=20s", "get"}) {
		return false
	}
	switch args[3] {
	case "pod":
		return slices.Equal(args[4:], []string{"--output=json", "--namespace=openbao"})
	case "statefulset":
		return slices.Equal(args[4:], []string{"openbao", "--output=json", "--namespace=openbao"})
	case "persistentvolumeclaim":
		member := strings.TrimPrefix(strings.TrimPrefix(args[4], "audit-"), "data-")
		return knownOpenBaoMember(member) && (args[4] == "audit-"+member || args[4] == "data-"+member) &&
			slices.Equal(args[5:], []string{"--output=json", "--namespace=openbao"})
	case "persistentvolume":
		return strings.HasPrefix(args[4], "pvc-") && slices.Equal(args[5:], []string{"--output=json"})
	case "volumes.longhorn.io":
		return strings.HasPrefix(args[4], "pvc-") &&
			slices.Equal(args[5:], []string{"--output=json", "--namespace=longhorn-system"})
	default:
		return false
	}
}

func openBaoAuditBackupReadCommand(ctx context.Context, input []byte, program string, args ...string) ([]byte, error) {
	if input != nil || !openBaoAuditBackupReadAllowed(program, args...) {
		return nil, errors.New("OpenBao audit backup observation permits only source and Kubernetes reads")
	}
	return inventoryExecuteCommand(ctx, program, args...)
}

func observeOpenBaoAuditBackup(ctx context.Context, c client, member, source string) (string, error) {
	if !knownOpenBaoMember(member) || c.context != "admin@prod" || sourceCurrent(ctx, c.run, source) != nil {
		return "", errOpenBaoAuditArchive
	}
	current, err := c.readOpenBaoAuditBackupSource(ctx, member)
	if err != nil {
		return "", err
	}
	observed, err := c.readOpenBaoAuditBackupSource(ctx, member)
	if err != nil || observed != current || sourceCurrent(ctx, c.run, source) != nil {
		return "", errOpenBaoAuditArchive
	}
	digest, err := current.confirmation()
	if err != nil {
		return "", errOpenBaoAuditArchive
	}
	return backupOpenBaoAuditOperation + ":" + member + ":" + digest, nil
}

func dispatchOpenBaoAuditBackupObservation(ctx context.Context, c client) error {
	member, err := authorizeOpenBaoAuditBackupObservation(os.Getenv)
	if err != nil {
		return err
	}
	confirmation, err := observeOpenBaoAuditBackup(ctx, c, member, os.Getenv("GITHUB_SHA"))
	if err != nil {
		return err
	}
	fmt.Printf("OPENBAO_AUDIT_BACKUP_SOURCE=OBSERVED confirmation=%s writes=0\n", confirmation)
	return nil
}
