package main

import (
	"strings"
	"testing"
)

func TestOpenBaoAuditReplayObservationRequiresExactReadOnlyScope(t *testing.T) {
	const member, backup = "openbao-2", "71234567890"
	env := map[string]string{
		"LONGHORN_V2_OPERATION": observeOpenBaoAuditReplayOperation,
		"LONGHORN_V2_CONFIRM":   observeOpenBaoAuditReplayOperation + ":" + member + ":" + backup,
		"GITHUB_ACTIONS":        "true", "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REPOSITORY": "devantler-tech/platform",
		"GITHUB_REF": "refs/heads/main", "GITHUB_RUN_ATTEMPT": "1", "RUNNER_ENVIRONMENT": "github-hosted",
		"GITHUB_WORKFLOW_REF": "devantler-tech/platform/.github/workflows/prepare-longhorn-v2-node.yaml@refs/heads/main",
		"GITHUB_SHA":          strings.Repeat("c", 40), "GITHUB_RUN_ID": "71234567891",
	}
	for _, tt := range []struct{ name, key, value string }{
		{name: "verified backup"},
		{name: "rerun", key: "GITHUB_RUN_ATTEMPT", value: "2"},
		{name: "branch", key: "GITHUB_REF", value: "refs/heads/feature"},
		{name: "own run", key: "GITHUB_RUN_ID", value: backup},
		{name: "wrong member", key: "LONGHORN_V2_CONFIRM", value: observeOpenBaoAuditReplayOperation + ":openbao-3:" + backup},
		{name: "wrong input", key: "LONGHORN_V2_NODE", value: "worker"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			gotMember, gotBackup, err := authorizeOpenBaoAuditReplayObservation(func(key string) string {
				if key == tt.key {
					return tt.value
				}
				return env[key]
			})
			if (err == nil) != (tt.key == "") || err == nil && (gotMember != member || gotBackup != backup) {
				t.Fatalf("unexpected replay observation authorization: %v", err)
			}
		})
	}

	prefix := []string{"--context=admin@prod", "--request-timeout=20s"}
	for _, args := range [][]string{
		{"get", "configmap", openBaoPairJournalName(member), "--output=json", "--namespace=" + openBaoPairJournalNamespace},
		{"get", "configmap", "openbao-audit-" + member + "-" + backup, "--output=json", "--namespace=velero"},
		{"get", "backups.velero.io", "openbao-audit-" + member + "-" + backup, "--output=json", "--namespace=velero"},
		{"get", "persistentvolumeclaims", "--output=json", "--all-namespaces"},
		{"get", "podvolumebackups.velero.io", "--output=json", "--namespace=velero"},
	} {
		if !openBaoAuditReplayReadAllowed("kubectl", append(prefix, args...)...) {
			t.Fatalf("the exact observer route was refused: %v", args)
		}
	}
	for _, args := range [][]string{
		{"create", "backups.velero.io", "other", "--output=json", "--namespace=velero"},
		{"get", "secret", "--output=json", "--all-namespaces"},
		{"get", "configmap", "other", "--output=json", "--namespace=" + openBaoPairJournalNamespace},
		{"get", "backups.velero.io", "some-other-backup", "--output=json", "--namespace=velero"},
	} {
		if openBaoAuditReplayReadAllowed("kubectl", append(prefix, args...)...) {
			t.Fatalf("an unrelated command passed the observer boundary: %v", args)
		}
	}
	endpoint := "repos/devantler-tech/platform/actions/runs/" + backup
	if !openBaoAuditReplayReadAllowed("gh", "api", endpoint) ||
		openBaoAuditReplayReadAllowed("gh", "api", endpoint, "--method=POST") ||
		openBaoAuditReplayReadAllowed("gh", "api", endpoint+"/logs") {
		t.Fatal("only the exact finished backup witness may be read")
	}
}
