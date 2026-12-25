package main

import (
	"errors"
	"regexp"
)

type invocation struct {
	run, revision, namespace string
	readOnly, rehearsal      bool
	backupOnly               bool
}

const recoveryPreflightConfirm = "verify-email-data-recovery-preflight"
const mailboxBackupConfirm = "verify-email-data-backup"

var (
	recoveryRunPattern      = regexp.MustCompile(`^[1-9][0-9]{6,19}$`)
	recoveryRevisionPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

func (i invocation) permitsMutation(kind, namespace, name string) bool {
	if i.readOnly || !recoveryRunPattern.MatchString(i.run) || !recoveryRevisionPattern.MatchString(i.revision) || i.namespace != "email-data-recovery-"+i.run {
		return false
	}
	if i.backupOnly {
		return kind == "Backup" && namespace == "velero" && name == i.namespace+"-backup"
	}
	if namespace == "" {
		return (kind == "Namespace" || kind == "StorageClass") && name == i.namespace
	}
	if namespace == i.namespace {
		switch kind {
		case "Pod":
			return name == "reader" || (i.rehearsal && rehearsalPod(name))
		case "PersistentVolumeClaim":
			return name == "data" || (i.rehearsal && name == migratedClaim)
		case "ConfigMap":
			return name == "datastore"
		case "Secret":
			return name == "storage-key" || name == "test-authentication" || (i.rehearsal && name == setupInputs)
		case "CiliumNetworkPolicy":
			return name == "isolation"
		}
	}
	if namespace == "velero" {
		switch kind {
		case "Backup":
			return !i.rehearsal && name == i.namespace+"-backup"
		case "DataDownload":
			return name == i.namespace+"-download"
		}
	}
	return false
}

func authorizeDataRecovery(env func(string) string) (invocation, error) {
	for key, expected := range map[string]string{
		"GITHUB_EVENT_NAME":   "workflow_dispatch",
		"GITHUB_REF":          "refs/heads/main",
		"GITHUB_REPOSITORY":   "devantler-tech/platform",
		"GITHUB_WORKFLOW_REF": "devantler-tech/platform/.github/workflows/verify-email-data-recovery.yaml@refs/heads/main",
		"GITHUB_ACTOR":        "devantler",
		"GITHUB_RUN_ATTEMPT":  "1",
		"RUNNER_ENVIRONMENT":  "github-hosted",
	} {
		if env(key) != expected {
			return invocation{}, errors.New("dispatch")
		}
	}
	run, revision := env("GITHUB_RUN_ID"), env("GITHUB_SHA")
	confirm := env("EMAIL_DATA_RECOVERY_CONFIRM")
	if (confirm != "verify-email-data-recovery" && confirm != recoveryPreflightConfirm && confirm != rehearsalConfirm && confirm != mailboxBackupConfirm) ||
		!recoveryRunPattern.MatchString(run) || !recoveryRevisionPattern.MatchString(revision) {
		return invocation{}, errors.New("dispatch")
	}
	return invocation{
		run: run, revision: revision, namespace: "email-data-recovery-" + run,
		readOnly: confirm == recoveryPreflightConfirm, rehearsal: confirm == rehearsalConfirm, backupOnly: confirm == mailboxBackupConfirm,
	}, nil
}
