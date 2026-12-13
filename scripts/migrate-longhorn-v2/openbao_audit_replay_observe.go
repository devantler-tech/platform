package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
)

const observeOpenBaoAuditReplayOperation = "observe-openbao-audit-replay"

func authorizeOpenBaoAuditReplayObservation(getenv func(string) string) (string, string, error) {
	raw := getenv("LONGHORN_V2_CONFIRM")
	fields := strings.Split(raw, ":")
	if len(fields) != 3 || fields[0] != observeOpenBaoAuditReplayOperation || !knownOpenBaoMember(fields[1]) ||
		!validCanonicalRunID(fields[2]) || fields[2] == getenv("GITHUB_RUN_ID") ||
		getenv("LONGHORN_V2_OPERATION") != observeOpenBaoAuditReplayOperation ||
		getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" {
		return "", "", errOpenBaoAuditArchive
	}
	if err := authorizeWorkflow(getenv, raw); err != nil {
		return "", "", err
	}
	return fields[1], fields[2], nil
}

func openBaoAuditReplayReadAllowed(program string, args ...string) bool {
	if program == "git" {
		return inventoryReadAllowed(program, args...)
	}
	if program == "gh" {
		if len(args) != 2 || args[0] != "api" {
			return false
		}
		run, exact := strings.CutPrefix(args[1], "repos/devantler-tech/platform/actions/runs/")
		return exact && validCanonicalRunID(run)
	}
	if program != "kubectl" || len(args) < 5 ||
		!slices.Equal(args[:3], []string{"--context=admin@prod", "--request-timeout=20s", "get"}) {
		return false
	}
	tail := args[4:]
	switch args[3] {
	case "persistentvolumeclaims":
		return slices.Equal(tail, []string{"--output=json", "--all-namespaces"})
	case "persistentvolume":
		return len(tail) == 2 && strings.HasPrefix(tail[0], "pvc-") && nativeRestoreUID(strings.TrimPrefix(tail[0], "pvc-")) && tail[1] == "--output=json"
	case "persistentvolumes", "volumeattachments.storage.k8s.io":
		return slices.Equal(tail, []string{"--output=json"})
	case "persistentvolumeclaim":
		return len(tail) == 3 && strings.HasPrefix(tail[0], "audit-") &&
			knownOpenBaoMember(strings.TrimPrefix(tail[0], "audit-")) &&
			slices.Equal(tail[1:], []string{"--output=json", "--namespace=openbao"})
	case "volumes.longhorn.io":
		return len(tail) == 3 && strings.HasPrefix(tail[0], "pvc-") && nativeRestoreUID(strings.TrimPrefix(tail[0], "pvc-")) &&
			slices.Equal(tail[1:], []string{"--output=json", "--namespace=longhorn-system"})
	case "backupstoragelocations.velero.io":
		return slices.Equal(tail, []string{"default", "--output=json", "--namespace=velero"})
	case "podvolumebackups.velero.io":
		return slices.Equal(tail, []string{"--output=json", "--namespace=velero"})
	case "backups.velero.io", "configmap":
		for _, member := range []string{"openbao-0", "openbao-1", "openbao-2"} {
			if args[3] == "configmap" && slices.Equal(tail, []string{openBaoPairJournalName(member), "--output=json", "--namespace=" + openBaoPairJournalNamespace}) {
				return true
			}
			if len(tail) == 3 && slices.Equal(tail[1:], []string{"--output=json", "--namespace=velero"}) {
				run, exact := strings.CutPrefix(tail[0], "openbao-audit-"+member+"-")
				if exact && validCanonicalRunID(run) {
					return true
				}
			}
		}
	}
	return false
}

func openBaoAuditReplayReadCommand(ctx context.Context, input []byte, program string, args ...string) ([]byte, error) {
	if input != nil || !openBaoAuditReplayReadAllowed(program, args...) {
		return nil, errors.New("OpenBao audit replay observation permits only the reviewed read routes")
	}
	return inventoryExecuteCommand(ctx, program, args...)
}

func dispatchOpenBaoAuditReplayObservation(ctx context.Context, c client) error {
	member, backupRun, err := authorizeOpenBaoAuditReplayObservation(os.Getenv)
	if err != nil {
		return err
	}
	source := os.Getenv("GITHUB_SHA")
	if c.context != "admin@prod" || sourceCurrent(ctx, c.run, source) != nil {
		return errOpenBaoAuditArchive
	}
	first, err := c.readOpenBaoAuditReplaySource(ctx, member, backupRun, time.Now().UTC())
	if err != nil {
		return err
	}
	current, err := c.readOpenBaoAuditReplaySource(ctx, member, backupRun, time.Now().UTC())
	if err != nil || first != current || sourceCurrent(ctx, c.run, source) != nil {
		return errOpenBaoAuditArchive
	}
	digest, err := current.confirmation()
	if err != nil {
		return err
	}
	fmt.Printf("OPENBAO_AUDIT_REPLAY_SOURCE=OBSERVED confirmation=%s:%s:%s:%s writes=0\n",
		replayOpenBaoAuditOperation, member, backupRun, digest)
	return nil
}
