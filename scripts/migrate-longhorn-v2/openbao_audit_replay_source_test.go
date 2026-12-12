package main

import (
	"strings"
	"testing"
)

func TestOpenBaoAuditReplayRequiresOneExactProtectedBackup(t *testing.T) {
	const member, backupRun = "openbao-2", "12345678902"
	digest := strings.Repeat("a", 64)
	for _, tt := range []struct {
		name, key, value string
	}{
		{name: "first protected attempt"},
		{name: "same run", key: "GITHUB_RUN_ID", value: backupRun},
		{name: "rerun", key: "GITHUB_RUN_ATTEMPT", value: "2"},
		{name: "branch", key: "GITHUB_REF", value: "refs/heads/feature"},
		{name: "unrelated operation", key: "LONGHORN_V2_OPERATION", value: "backup-openbao-audit"},
		{name: "unrelated scope", key: "LONGHORN_V2_DATABASE", value: "kagent-db"},
		{name: "wrong member", key: "LONGHORN_V2_CONFIRM", value: "replay-openbao-audit:openbao-3:" + backupRun + ":" + digest},
		{name: "noncanonical backup", key: "LONGHORN_V2_CONFIRM", value: "replay-openbao-audit:openbao-2:0" + backupRun + ":" + digest},
		{name: "absent confirmation", key: "LONGHORN_V2_CONFIRM", value: "replay-openbao-audit:openbao-2:" + backupRun},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := map[string]string{
				"LONGHORN_V2_OPERATION": "replay-openbao-audit",
				"LONGHORN_V2_CONFIRM":   "replay-openbao-audit:" + member + ":" + backupRun + ":" + digest,
				"GITHUB_ACTIONS":        "true", "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REPOSITORY": "devantler-tech/platform",
				"GITHUB_REF": "refs/heads/main", "GITHUB_RUN_ATTEMPT": "1", "RUNNER_ENVIRONMENT": "github-hosted",
				"GITHUB_WORKFLOW_REF": "devantler-tech/platform/.github/workflows/prepare-longhorn-v2-node.yaml@refs/heads/main",
				"GITHUB_SHA":          strings.Repeat("b", 40), "GITHUB_RUN_ID": "12345678901",
			}
			if tt.key != "" {
				env[tt.key] = tt.value
			}
			req, err := authorizeOpenBaoAuditReplay(func(key string) string { return env[key] })
			if (err == nil) != (tt.key == "") || err == nil && (req.Member != member || req.BackupRun != backupRun || req.Confirmation != digest) {
				t.Fatalf("unexpected replay authorization: %v", err)
			}
		})
	}
}

func TestOpenBaoAuditRecoveryCannotClaimItsOwnRun(t *testing.T) {
	const earlier = "71234567890"
	source, digest := strings.Repeat("a", 40), strings.Repeat("b", 64)
	for _, tt := range []struct{ name, key, value string }{
		{name: "first protected recovery"},
		{name: "same invocation", key: "GITHUB_RUN_ID", value: earlier},
		{name: "rerun", key: "GITHUB_RUN_ATTEMPT", value: "2"},
		{name: "branch", key: "GITHUB_REF", value: "refs/heads/feature"},
		{name: "unexpected node", key: "LONGHORN_V2_NODE", value: "prod-worker-1"},
		{name: "missing original source", key: "LONGHORN_V2_CONFIRM", value: "recover-openbao-audit-replay:" + earlier + ":" + digest},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := map[string]string{
				"LONGHORN_V2_OPERATION": recoverOpenBaoAuditReplayOperation,
				"LONGHORN_V2_CONFIRM":   "recover-openbao-audit-replay:" + earlier + ":" + source + ":" + digest,
				"GITHUB_ACTIONS":        "true", "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REPOSITORY": "devantler-tech/platform",
				"GITHUB_REF": "refs/heads/main", "GITHUB_RUN_ATTEMPT": "1", "RUNNER_ENVIRONMENT": "github-hosted",
				"GITHUB_WORKFLOW_REF": "devantler-tech/platform/.github/workflows/prepare-longhorn-v2-node.yaml@refs/heads/main",
				"GITHUB_SHA":          strings.Repeat("c", 40), "GITHUB_RUN_ID": "71234567891",
			}
			if tt.key != "" {
				env[tt.key] = tt.value
			}
			req, err := authorizeOpenBaoAuditReplayRecovery(func(key string) string { return env[key] })
			if (err == nil) != (tt.key == "") || err == nil && (req.Run != earlier || req.Source != source || req.Confirmation != digest) {
				t.Fatalf("unexpected interrupted replay authorization: %v", err)
			}
		})
	}
}

func TestOpenBaoAuditReplayConfirmationBindsBothIndependentSources(t *testing.T) {
	source := openBaoAuditReplaySource{
		Original: openBaoAuditOriginal{Journal: benchmarkResource{UID: "journal"}, Disk: openBaoProviderDisk{ProviderHandle: "123"},
			ClaimReference: `{"uid":"original-claim","resourceVersion":"21"}`},
		Snapshot: openBaoAuditSnapshot{Backup: benchmarkResource{UID: "backup"}, Snapshot: strings.Repeat("a", 32)},
	}
	digest, err := source.confirmation()
	if err != nil || !retentionDigest.MatchString(digest) {
		t.Fatal("the replay scope needs a stable confirmation")
	}
	for _, change := range []func(*openBaoAuditReplaySource){
		func(s *openBaoAuditReplaySource) { s.Original.Journal.UID = "other" },
		func(s *openBaoAuditReplaySource) { s.Original.Disk.ProviderHandle = "456" },
		func(s *openBaoAuditReplaySource) {
			s.Original.ClaimReference = `{"uid":"original-claim","resourceVersion":"22"}`
		},
		func(s *openBaoAuditReplaySource) { s.Snapshot.Backup.UID = "other" },
		func(s *openBaoAuditReplaySource) { s.Snapshot.Snapshot = strings.Repeat("b", 32) },
	} {
		changed := source
		change(&changed)
		got, err := changed.confirmation()
		if err != nil || got == digest {
			t.Fatal("a scope change accepted the previous confirmation")
		}
	}
}
