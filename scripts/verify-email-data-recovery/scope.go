package main

import (
	"errors"
	"regexp"
)

type invocation struct {
	run, revision, namespace string
	readOnly, rehearsal      bool
	backupOnly               bool
	// copyOnly goes with rehearsal: it reads the restored copy and migrates nothing.
	copyOnly bool
}

const recoveryPreflightConfirm = "verify-email-data-recovery-preflight"
const mailboxBackupConfirm = "verify-email-data-backup"
const nightlyCopyConfirm = "verify-email-nightly-copy"

var (
	recoveryRunPattern      = regexp.MustCompile(`^[1-9][0-9]{6,19}$`)
	recoveryRevisionPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// migrates tells whether the run may make the steps and the volume of a migration.
func (i invocation) migrates() bool { return i.rehearsal && !i.copyOnly }

// replicas is how many copies the restored volume has. What only reads a nightly copy needs
// one; the proof and the rehearsal use the storage as the serving volume does.
func (i invocation) replicas() int {
	if i.copyOnly {
		return 1
	}
	return 3
}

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
			return name == "reader" || (i.migrates() && rehearsalPod(name))
		case "PersistentVolumeClaim":
			return name == "data" || (i.migrates() && name == migratedClaim)
		case "ConfigMap":
			return name == "datastore"
		case "Secret":
			return name == "storage-key" || name == "test-authentication" || (i.migrates() && name == setupInputs)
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
	if (confirm != "verify-email-data-recovery" && confirm != recoveryPreflightConfirm && confirm != rehearsalConfirm && confirm != mailboxBackupConfirm && confirm != nightlyCopyConfirm) ||
		!recoveryRunPattern.MatchString(run) || !recoveryRevisionPattern.MatchString(revision) {
		return invocation{}, errors.New("dispatch")
	}
	return invocation{
		run: run, revision: revision, namespace: "email-data-recovery-" + run,
		readOnly: confirm == recoveryPreflightConfirm, rehearsal: confirm == rehearsalConfirm || confirm == nightlyCopyConfirm, backupOnly: confirm == mailboxBackupConfirm,
		copyOnly: confirm == nightlyCopyConfirm,
	}, nil
}
