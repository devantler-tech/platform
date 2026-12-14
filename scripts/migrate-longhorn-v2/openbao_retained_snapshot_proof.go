package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/devantler-tech/platform/internal/strictjson"
)

const (
	observeRetainedOpenBaoSnapshot = "observe-retained-openbao-snapshot-metadata"
	openBaoSnapshotProofWorkflow   = ".github/workflows/verify-openbao-backup-recovery.yaml"
)

type retainedOpenBaoProof struct {
	Run, Source string
}

func authorizeRetainedOpenBaoSnapshot(getenv func(string) string) (retainedOpenBaoProof, error) {
	raw := getenv("LONGHORN_V2_CONFIRM")
	fields := strings.Split(raw, ":")
	if len(fields) != 3 || fields[0] != observeRetainedOpenBaoSnapshot || getenv("LONGHORN_V2_OPERATION") != fields[0] ||
		getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" ||
		!validBenchmarkOwner(fields[1], fields[2]) || authorizeWorkflow(getenv, raw) != nil {
		return retainedOpenBaoProof{}, errRetainedOpenBaoSnapshot
	}
	return retainedOpenBaoProof{Run: fields[1], Source: fields[2]}, nil
}

func observeRetainedOpenBaoSnapshotMetadata(ctx context.Context, c client, getenv func(string) string) (string, error) {
	proof, err := authorizeRetainedOpenBaoSnapshot(getenv)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	if err := verifyRetainedOpenBaoRecovery(ctx, c, proof); err != nil {
		return "", err
	}
	source := getenv("GITHUB_SHA")
	metadata, err := readRetainedOpenBaoSnapshotMetadata(ctx, c, nil, getenv("HCLOUD_TOKEN"), source)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("RETAINED_OPENBAO_SNAPSHOT=VERIFIED provider=DETACHED reclaim=RETAIN gitOpsOwner=ABSENT v2Writer=VERIFIED offsiteRecovery=VERIFIED sizeGiB=%d terminalJobs=%d digest=%s writes=0",
		metadata.Bytes>>30, metadata.TerminalJobCount, retainedOpenBaoSnapshotDigest(source, proof, metadata)), nil
}

func retainedOpenBaoSnapshotDigest(source string, proof retainedOpenBaoProof, metadata retainedOpenBaoSnapshotMetadata) string {
	raw, _ := json.Marshal(struct {
		Source string
		Proof  retainedOpenBaoProof
		Disk   retainedOpenBaoSnapshotMetadata
	}{source, proof, metadata})
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

func verifyRetainedOpenBaoRecovery(ctx context.Context, c client, proof retainedOpenBaoProof) error {
	if c.run == nil || !validBenchmarkOwner(proof.Run, proof.Source) {
		return errRetainedOpenBaoSnapshot
	}
	const repo = "repos/devantler-tech/platform/"
	var checked struct {
		SHA    string `json:"sha"`
		Commit struct {
			Verification struct {
				Verified bool   `json:"verified"`
				Reason   string `json:"reason"`
			} `json:"verification"`
		} `json:"commit"`
	}
	if err := readRetainedSnapshotReceipt(ctx, c, repo+"commits/"+proof.Source, &checked); err != nil ||
		checked.SHA != proof.Source || !checked.Commit.Verification.Verified || checked.Commit.Verification.Reason != "valid" {
		return errRetainedOpenBaoSnapshot
	}
	var selected struct {
		finishedMigrationRun
		Workflow int64 `json:"workflow_id"`
	}
	attempt := repo + "actions/runs/" + proof.Run + "/attempts/1"
	want, _ := strconv.ParseInt(proof.Run, 10, 64)
	if err := readRetainedSnapshotReceipt(ctx, c, attempt, &selected); err != nil || selected.ID != want ||
		selected.Workflow != 399022937 || selected.Path != openBaoSnapshotProofWorkflow || selected.Source != proof.Source ||
		selected.Branch != "main" || selected.Event != "workflow_dispatch" || selected.Attempt != 1 ||
		selected.Status != "completed" || selected.Conclusion != "success" {
		return errRetainedOpenBaoSnapshot
	}
	var jobs struct {
		Total int `json:"total_count"`
		Jobs  []struct {
			ID         int64  `json:"id"`
			Name       string `json:"name"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
			Steps      []struct {
				Name       string `json:"name"`
				Conclusion string `json:"conclusion"`
			} `json:"steps"`
		} `json:"jobs"`
	}
	if err := readRetainedSnapshotReceipt(ctx, c, attempt+"/jobs?per_page=100", &jobs); err != nil || jobs.Total != 1 || len(jobs.Jobs) != 1 {
		return errRetainedOpenBaoSnapshot
	}
	job := jobs.Jobs[0]
	if job.ID <= 0 || job.Name != "Restore an independent backup without changing production" ||
		job.Status != "completed" || job.Conclusion != "success" {
		return errRetainedOpenBaoSnapshot
	}
	confirmed := make(map[string]int, len(job.Steps))
	for _, step := range job.Steps {
		if step.Conclusion == "success" {
			confirmed[step.Name]++
		}
	}
	if confirmed["Require main and typed confirmation"] != 1 ||
		confirmed["Read the fixed backup inputs and prove isolated recovery"] != 1 {
		return errRetainedOpenBaoSnapshot
	}
	log, err := c.run(ctx, nil, "gh", "api", "--allow-escape-sequences", repo+"actions/jobs/"+strconv.FormatInt(job.ID, 10)+"/logs")
	return checkRetainedOpenBaoRecoveryLog(log, err)
}

func readRetainedSnapshotReceipt(ctx context.Context, c client, endpoint string, target any) error {
	raw, err := c.run(ctx, nil, "gh", "api", endpoint)
	canonical := map[string][]string{
		"":                    {"id", "status", "conclusion", "head_sha", "head_branch", "event", "run_attempt", "path", "workflow_id", "total_count", "jobs", "sha", "commit"},
		"commit":              {"verification"},
		"commit.verification": {"verified", "reason"},
		"jobs[]":              {"id", "name", "status", "conclusion", "steps"},
		"jobs[].steps[]":      {"name", "conclusion"},
	}
	if err != nil || len(raw) > 1024*1024 || strictjson.Validate(raw, canonical) != nil || json.Unmarshal(raw, target) != nil ||
		!commandContextActive(ctx) {
		return errRetainedOpenBaoSnapshot
	}
	return nil
}

func checkRetainedOpenBaoRecoveryLog(raw []byte, err error) error {
	if err != nil || len(raw) == 0 || len(raw) > 2*1024*1024 {
		return errRetainedOpenBaoSnapshot
	}
	count := 0
	for line := range bytes.SplitSeq(raw, []byte("\n")) {
		stamp, message, found := bytes.Cut(bytes.TrimSuffix(line, []byte("\r")), []byte(" "))
		if !found || !bytes.Equal(message, []byte("OPENBAO_BACKUP_RESTORE=PASS records=3 version=2.7.3")) {
			continue
		}
		if _, err := time.Parse(time.RFC3339Nano, string(stamp)); err == nil {
			count++
		}
	}
	if count != 1 {
		return errRetainedOpenBaoSnapshot
	}
	return nil
}
