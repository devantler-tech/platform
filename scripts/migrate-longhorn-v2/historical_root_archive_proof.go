package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/devantler-tech/platform/internal/strictjson"
)

var errHistoricalRootArchiveProof = errors.New("retained Longhorn snapshot workflow proof is unverified")

const historicalRootDigestMarker = "HISTORICAL_ROOT_DIGEST="
const historicalRootProofLogLimit = 2 << 20

var historicalRootDigestLine = regexp.MustCompile(
	`^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?Z) HISTORICAL_ROOT_DIGEST=VERIFIED bytes=2147483648 copies=2 sha256=([a-f0-9]{64}) writes=0$`,
)

type historicalRootArchiveProof struct {
	Run, Source, Job, Digest, Binding string
}

func (p historicalRootArchiveProof) valid() bool {
	return validBenchmarkOwner(p.Run, p.Source) && validBenchmarkOwner(p.Job, p.Source) &&
		retentionDigest.MatchString(p.Digest) &&
		p.Binding == historicalCommitment(historicalRootLookup, historicalRootPlan, p.Run, p.Source, p.Job, p.Digest)
}

// readHistoricalRootArchiveProof authenticates the fixed, successful
// digest-only workflow on a reviewed ancestor of the current writer.
func readHistoricalRootArchiveProof(ctx context.Context, c client, current, proofRun, proofSource string) (historicalRootArchiveProof, error) {
	var zero historicalRootArchiveProof
	if !validBenchmarkOwner(proofRun, proofSource) || !validBenchmarkOwner(proofRun, current) {
		return zero, errHistoricalRootArchiveProof
	}
	ctx, cancel := context.WithTimeout(ctx, 55*time.Second)
	defer cancel()
	run, err := readFinishedWorkflowRun(ctx, c, proofRun, proofSource, false,
		func(path string) bool { return path == historicalRootWorkflow })
	if err != nil || run.Attempt != 1 || run.Conclusion != "success" ||
		verifyHistoricalRootProofRevision(ctx, c, current, proofSource) != nil {
		return zero, errHistoricalRootArchiveProof
	}
	raw, err := c.run(ctx, nil, "gh", "api",
		"repos/devantler-tech/platform/actions/runs/"+proofRun+"/attempts/1/jobs?per_page=100")
	if err != nil {
		return zero, errHistoricalRootArchiveProof
	}
	job, step, err := bindHistoricalRootProofJob(raw, run)
	if err != nil {
		return zero, errHistoricalRootArchiveProof
	}
	jobID := strconv.FormatInt(job, 10)
	raw, err = c.run(ctx, nil, "gh", "api", "--allow-escape-sequences",
		"repos/devantler-tech/platform/actions/jobs/"+jobID+"/logs")
	if err != nil {
		return zero, errHistoricalRootArchiveProof
	}
	digest, err := readHistoricalRootProofDigest(raw, step)
	if err != nil || sourceCurrent(ctx, c.run, current) != nil {
		return zero, errHistoricalRootArchiveProof
	}
	binding := historicalCommitment(historicalRootLookup, historicalRootPlan, proofRun, proofSource, jobID, digest)
	return historicalRootArchiveProof{Run: proofRun, Source: proofSource, Job: jobID, Digest: digest, Binding: binding}, nil
}

func verifyHistoricalRootProofRevision(ctx context.Context, c client, current, source string) error {
	return verifyHistoricalRootReviewedRevision(ctx, c, current, source,
		historicalRootWorkflow, "scripts/migrate-longhorn-v2/authorization.go",
		"scripts/migrate-longhorn-v2/historical_root_proof.go", "scripts/migrate-longhorn-v2/detached_v1_source.go",
		"scripts/migrate-longhorn-v2/detached_v1_snapshot.go", "scripts/migrate-longhorn-v2/detached_v1_replica_snapshot.go")
}

func verifyHistoricalRootReviewedRevision(ctx context.Context, c client, current, source string, paths ...string) error {
	raw, err := c.run(ctx, nil, "gh", "api", "repos/devantler-tech/platform/commits/"+source)
	if err != nil || len(raw) > 1<<20 || strictjson.Validate(raw, map[string][]string{
		"": {"sha", "commit"}, "commit": {"verification"}, "commit.verification": {"verified", "reason"},
	}) != nil {
		return errHistoricalRootArchiveProof
	}
	var commit struct {
		SHA    string `json:"sha"`
		Commit struct {
			Verification struct {
				Verified bool   `json:"verified"`
				Reason   string `json:"reason"`
			} `json:"verification"`
		} `json:"commit"`
	}
	if json.Unmarshal(raw, &commit) != nil || commit.SHA != source || !commit.Commit.Verification.Verified ||
		commit.Commit.Verification.Reason != "valid" {
		return errHistoricalRootArchiveProof
	}
	main, err := c.run(ctx, nil, "git", "rev-list", "--first-parent", current)
	if err != nil || !slices.Contains(strings.Split(string(main), "\n"), source) {
		return errHistoricalRootArchiveProof
	}
	args := append([]string{"diff", "--quiet", "--no-ext-diff", source, current, "--"}, paths...)
	_, err = c.run(ctx, nil, "git", args...)
	if err != nil {
		return errHistoricalRootArchiveProof
	}
	return nil
}

type historicalRootJobStep struct {
	Name        string    `json:"name"`
	Status      string    `json:"status"`
	Conclusion  string    `json:"conclusion"`
	Number      int       `json:"number"`
	StartedAt   time.Time `json:"started_at"`
	CompletedAt time.Time `json:"completed_at"`
}

func bindHistoricalRootProofJob(raw []byte, run finishedMigrationRun) (int64, historicalRootJobStep, error) {
	return bindHistoricalRootJob(raw, run, "Compare retained snapshot replicas",
		"Require the confirmed first attempt on main", "Check out the reviewed revision",
		"Require current main", "Compile the snapshot verifier", "Install the verified Kubernetes client", "Compare two stopped replicas")
}

func bindHistoricalRootJob(raw []byte, run finishedMigrationRun, jobName string, requiredSteps ...string) (int64, historicalRootJobStep, error) {
	var zero historicalRootJobStep
	var response struct {
		Total int `json:"total_count"`
		Jobs  []struct {
			ID         int64                   `json:"id"`
			RunID      int64                   `json:"run_id"`
			Attempt    int                     `json:"run_attempt"`
			SHA        string                  `json:"head_sha"`
			Name       string                  `json:"name"`
			Status     string                  `json:"status"`
			Conclusion string                  `json:"conclusion"`
			Steps      []historicalRootJobStep `json:"steps"`
		} `json:"jobs"`
	}
	if len(raw) > 1<<20 || strictjson.Validate(raw, map[string][]string{
		"":               {"total_count", "jobs"},
		"jobs[]":         {"id", "run_id", "run_attempt", "head_sha", "name", "status", "conclusion", "steps"},
		"jobs[].steps[]": {"name", "status", "conclusion", "number", "started_at", "completed_at"},
	}) != nil || json.Unmarshal(raw, &response) != nil || response.Total != 1 || len(response.Jobs) != 1 {
		return 0, zero, errHistoricalRootArchiveProof
	}
	job := response.Jobs[0]
	if job.ID <= 0 || job.RunID != run.ID || job.Attempt != 1 || job.SHA != run.Source ||
		job.Name != jobName || job.Status != "completed" || job.Conclusion != "success" {
		return 0, zero, errHistoricalRootArchiveProof
	}
	var compared historicalRootJobStep
	var number int
	for _, name := range requiredSteps {
		var selected historicalRootJobStep
		for _, step := range job.Steps {
			if step.Name == name {
				if selected.Name != "" || step.Status != "completed" || step.Conclusion != "success" {
					return 0, zero, errHistoricalRootArchiveProof
				}
				selected = step
			}
		}
		if selected.Number <= number || selected.StartedAt.IsZero() || selected.CompletedAt.Before(selected.StartedAt) {
			return 0, zero, errHistoricalRootArchiveProof
		}
		number, compared = selected.Number, selected
	}
	return job.ID, compared, nil
}

func readHistoricalRootProofDigest(raw []byte, compared historicalRootJobStep) (string, error) {
	return readHistoricalRootStepVerdict(raw, compared, historicalRootDigestMarker, historicalRootDigestLine)
}

// The verdict must occur exactly once inside the exact successful step. The
// pattern returns the timestamp as its first group and the bound value second.
func readHistoricalRootStepVerdict(raw []byte, step historicalRootJobStep, marker string, pattern *regexp.Regexp) (string, error) {
	if len(raw) > historicalRootProofLogLimit || step.StartedAt.IsZero() || step.CompletedAt.Before(step.StartedAt) {
		return "", errHistoricalRootArchiveProof
	}
	var digest string
	lines := bufio.NewScanner(bytes.NewReader(raw))
	for lines.Scan() {
		line := lines.Text()
		if !strings.HasPrefix(line, marker) {
			_, body, ok := strings.Cut(line, " ")
			if !ok || !strings.HasPrefix(body, marker) {
				continue
			}
		}
		matches := pattern.FindStringSubmatch(line)
		if digest != "" || len(matches) != 3 {
			return "", errHistoricalRootArchiveProof
		}
		when, err := time.Parse(time.RFC3339Nano, matches[1])
		if err != nil || when.Before(step.StartedAt) || when.Truncate(time.Second).After(step.CompletedAt) {
			return "", errHistoricalRootArchiveProof
		}
		digest = matches[2]
	}
	if lines.Err() != nil || digest == "" {
		return "", errHistoricalRootArchiveProof
	}
	return digest, nil
}
