package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const actualBudgetResidualFailureLine = "Actual Budget isolated restore held: the isolated data transfer is unverified: required readiness was not proven within the bounded recovery window"

type actualBudgetResidualFailureProof struct {
	Owner          actualBudgetPriorRestore
	Job, LogDigest string
}

func verifyFailedActualBudgetAttempt(ctx context.Context, c client, run, source string) error {
	attempt, err := readFinishedMigrationRun(ctx, c, run, source)
	if err != nil || attempt.Attempt != 1 || attempt.Conclusion != "failure" || attempt.Path != ".github/workflows/prepare-longhorn-v2-node.yaml" {
		return errors.Join(err, errActualBudgetResidual)
	}
	first, err := readFinishedMigrationRunAttempt(ctx, c, run, source, true)
	if err != nil || first != attempt {
		return errors.Join(err, errActualBudgetResidual)
	}
	return nil
}

func readActualBudgetResidualFailure(ctx context.Context, c client, run, source string) (actualBudgetResidualFailureProof, error) {
	var zero actualBudgetResidualFailureProof
	if err := verifyFailedActualBudgetAttempt(ctx, c, run, source); err != nil {
		return zero, err
	}
	const repository = "repos/devantler-tech/platform/actions/"
	data, err := c.run(ctx, nil, "gh", "api", repository+"runs/"+run+"/attempts/1/jobs?per_page=100")
	var jobs struct {
		Count int `json:"total_count"`
		Jobs  []struct {
			ID                       uint64 `json:"id"`
			Name, Status, Conclusion string
			Steps                    []struct{ Name, Status, Conclusion string }
		}
	}
	if err != nil || json.Unmarshal(data, &jobs) != nil || jobs.Count == 0 || jobs.Count > 100 || jobs.Count != len(jobs.Jobs) {
		return zero, errors.Join(err, errActualBudgetResidual)
	}
	var id uint64
	for _, job := range jobs.Jobs {
		if job.Name != "Run the selected guarded migration step" {
			continue
		}
		if id != 0 || job.ID == 0 || job.Status != "completed" || job.Conclusion != "failure" {
			return zero, errActualBudgetResidual
		}
		var failedSteps, migrationFailures int
		for _, step := range job.Steps {
			if step.Conclusion == "failure" {
				failedSteps++
				if step.Status == "completed" && step.Name == "Run the confirmed migration preparation" {
					migrationFailures++
				}
			}
		}
		if failedSteps != 1 || migrationFailures != 1 {
			return zero, errActualBudgetResidual
		}
		id = job.ID
	}
	if id == 0 {
		return zero, errActualBudgetResidual
	}
	job := strconv.FormatUint(id, 10)
	help, err := c.run(ctx, nil, "gh", "api", "--help")
	if err != nil {
		return zero, errors.Join(err, errActualBudgetResidual)
	}
	args := []string{"api"}
	// Older clients emit raw log bytes without a flag. Newer clients require
	// explicit permission for escape sequences, which stay in the captured log.
	if strings.Contains(string(help), "--allow-escape-sequences") {
		args = append(args, "--allow-escape-sequences")
	}
	log, err := c.run(ctx, nil, "gh", append(args, repository+"jobs/"+job+"/logs")...)
	if err != nil {
		return zero, errors.Join(err, errActualBudgetResidual)
	}
	owner, err := actualBudgetResidualOwner(log, run, source)
	if err != nil {
		return zero, err
	}
	if owner.run != run {
		if err := verifyFailedActualBudgetAttempt(ctx, c, owner.run, owner.source); err != nil {
			return zero, err
		}
	}
	return actualBudgetResidualFailureProof{Owner: owner, Job: job, LogDigest: fmt.Sprintf("%x", sha256.Sum256(log))}, nil
}

// A resume uses the confirmed preparation namespace. An original restore or
// retry creates its own namespace, even when it acknowledges a rejected restore.
func actualBudgetResidualOwner(log []byte, run, source string) (actualBudgetPriorRestore, error) {
	var zero actualBudgetPriorRestore
	if len(log) == 0 || len(log) > 16<<20 || !validBenchmarkOwner(run, source) {
		return zero, errActualBudgetResidual
	}
	raw := string(log)
	if strings.Contains(raw, "ACTUAL_BUDGET_V2_RESTORE=VERIFIED") || strings.Contains(raw, "ACTUAL_BUDGET_RESTORED_CONTENT=VERIFIED") {
		return zero, errActualBudgetResidual
	}
	failures := 0
	var operation, confirmation string
	for _, line := range strings.Split(raw, "\n") {
		timestamp, message, found := strings.Cut(line, " ")
		if !found {
			continue
		}
		message = strings.TrimSpace(message)
		switch {
		case message == actualBudgetResidualFailureLine:
			if _, err := time.Parse(time.RFC3339Nano, timestamp); err == nil {
				failures++
			}
		case strings.HasPrefix(message, "LONGHORN_V2_OPERATION: "):
			next := strings.TrimPrefix(message, "LONGHORN_V2_OPERATION: ")
			if _, err := time.Parse(time.RFC3339Nano, timestamp); err != nil || (operation != "" && operation != next) {
				return zero, errActualBudgetResidual
			}
			operation = next
		case strings.HasPrefix(message, "LONGHORN_V2_CONFIRM: "):
			next := strings.TrimPrefix(message, "LONGHORN_V2_CONFIRM: ")
			if _, err := time.Parse(time.RFC3339Nano, timestamp); err != nil || (confirmation != "" && confirmation != next) {
				return zero, errActualBudgetResidual
			}
			confirmation = next
		}
	}
	opts, err := parseActualBudgetRestoreConfirmation(operation, confirmation, run)
	if failures != 1 || err != nil {
		return zero, errActualBudgetResidual
	}
	if opts.prior != nil {
		return *opts.prior, nil
	}
	return actualBudgetPriorRestore{run: run, source: source}, nil
}
