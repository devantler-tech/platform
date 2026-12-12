package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

const actualBudgetResidualFailureLine = "Actual Budget isolated restore held: the isolated data transfer is unverified: required readiness was not proven within the bounded recovery window"

func readActualBudgetResidualFailure(ctx context.Context, c client, priorRun string) (string, string, error) {
	const repository = "repos/devantler-tech/platform/actions/"
	data, err := c.run(ctx, nil, "gh", "api", repository+"runs/"+priorRun+"/attempts/1/jobs?per_page=100")
	var jobs struct {
		Count int `json:"total_count"`
		Jobs  []struct {
			ID                       uint64 `json:"id"`
			Name, Status, Conclusion string
			Steps                    []struct{ Name, Status, Conclusion string }
		}
	}
	if err != nil || json.Unmarshal(data, &jobs) != nil || jobs.Count == 0 || jobs.Count > 100 || jobs.Count != len(jobs.Jobs) {
		return "", "", errors.Join(err, errActualBudgetResidual)
	}
	var id uint64
	for _, job := range jobs.Jobs {
		if job.Name != "Run the selected guarded migration step" {
			continue
		}
		if id != 0 || job.ID == 0 || job.Status != "completed" || job.Conclusion != "failure" {
			return "", "", errActualBudgetResidual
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
			return "", "", errActualBudgetResidual
		}
		id = job.ID
	}
	if id == 0 {
		return "", "", errActualBudgetResidual
	}
	job := strconv.FormatUint(id, 10)
	log, err := c.run(ctx, nil, "gh", "api", "--allow-escape-sequences", repository+"jobs/"+job+"/logs")
	if err != nil || !actualBudgetResidualFailure(log) {
		return "", "", errors.Join(err, errActualBudgetResidual)
	}
	return job, fmt.Sprintf("%x", sha256.Sum256(log)), nil
}

func actualBudgetResidualFailure(log []byte) bool {
	if len(log) == 0 || len(log) > 16<<20 {
		return false
	}
	raw := string(log)
	if strings.Contains(raw, "ACTUAL_BUDGET_V2_RESTORE=VERIFIED") || strings.Contains(raw, "ACTUAL_BUDGET_RESTORED_CONTENT=VERIFIED") {
		return false
	}
	failures, matchingOperation := 0, false
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasSuffix(line, actualBudgetResidualFailureLine) {
			failures++
		}
		for _, operation := range []string{actualBudgetRestoreOperation, actualBudgetRestoreResume, actualBudgetRestoreRetry} {
			matchingOperation = matchingOperation || strings.HasSuffix(line, "LONGHORN_V2_OPERATION: "+operation)
		}
	}
	return matchingOperation && failures == 1
}
