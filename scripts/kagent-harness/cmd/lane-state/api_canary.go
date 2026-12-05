package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	apiCanaryWindow  = 3 * time.Minute
	apiCanaryReceipt = "claude-api-canary.txt"
	apiCanaryModel   = "claude-opus-5-5"
)

type apiCanary struct {
	starts [2]time.Time
	slot   int
}

func newAPICanary(schedule string, now time.Time) (*apiCanary, error) {
	values := strings.Fields(schedule)
	if len(values) != 2 {
		return nil, errors.New("expected two start times for the Claude API canary")
	}
	canary := &apiCanary{slot: -1}
	for i, value := range values {
		start, err := time.Parse(time.RFC3339, value)
		if err != nil || start.UTC().Format(time.RFC3339) != value || start.Second() != 0 {
			return nil, errors.New("expected an exact UTC minute for the Claude API canary")
		}
		canary.starts[i] = start
		if !now.Before(start) && now.Before(start.Add(apiCanaryWindow)) {
			canary.slot = i
		}
	}
	if canary.starts[1].Sub(canary.starts[0]) < apiCanaryWindow {
		return nil, errors.New("expected two ordered, separate windows for the Claude API canary")
	}
	if canary.slot == -1 {
		return nil, errors.New("outside the approved Claude API canary windows")
	}
	return canary, nil
}

func (c *apiCanary) deadline() time.Time {
	return c.starts[c.slot].Add(apiCanaryWindow)
}

// invocationDeadline binds the approved slot to the native harness's
// controller-verified cron execution before the runner can reach its store.
func (c *apiCanary) invocationDeadline(proofJSON, scheduleID string, now time.Time) (time.Time, error) {
	var proof struct {
		ScheduledRunID string    `json:"scheduledRunId"`
		ExecutionID    string    `json:"executionId"`
		ScheduledTime  time.Time `json:"scheduledTime"`
		Deadline       time.Time `json:"deadline"`
	}
	if err := json.Unmarshal([]byte(proofJSON), &proof); err != nil ||
		scheduleID == "" || proof.ScheduledRunID != scheduleID || proof.ExecutionID == "" ||
		!proof.ScheduledTime.Equal(c.starts[c.slot]) || !proof.Deadline.After(now) {
		return time.Time{}, errors.New("the Claude API canary requires a verified scheduler invocation for its approved slot")
	}
	if proof.Deadline.Before(c.deadline()) {
		return proof.Deadline, nil
	}
	return c.deadline(), nil
}

func (c *apiCanary) admit(ctx context.Context, lease *stateLease, workspace string) error {
	prior, err := os.ReadFile(filepath.Join(workspace, apiCanaryReceipt))
	if c.slot == 0 && !errors.Is(err, os.ErrNotExist) {
		return errors.New("the first Claude API canary requires a fresh receipt")
	}
	if c.slot == 1 && (err != nil || string(prior) != c.completed(0)) {
		return errors.New("the second Claude API canary did not restore the first receipt")
	}

	// Reserve the slot outside the archive while holding the same WebDAV
	// lease. A failed or interrupted inference still consumes its slot.
	path := fmt.Sprintf("%sclaude-api-canary-attempt-%d", stateFolder, c.slot+1)
	response, err := lease.store.request(ctx, http.MethodGet, path, nil, nil)
	if err != nil {
		return err
	}
	if response.StatusCode == http.StatusOK {
		_ = response.Body.Close()
		return errors.New("this Claude API canary slot already attempted inference")
	}
	if err := closeResponse(response, http.StatusNotFound); err != nil {
		return err
	}
	response, err = lease.store.request(ctx, http.MethodPut, path, strings.NewReader(c.starts[c.slot].Format(time.RFC3339)+"\n"),
		http.Header{"If": {"(" + lease.token + ")"}, "If-None-Match": {"*"}, "Content-Type": {"text/plain"}})
	if err != nil {
		return err
	}
	return closeResponse(response, http.StatusCreated)
}

func (c *apiCanary) completed(slot int) string {
	return "completed " + c.starts[slot].Format(time.RFC3339) + "\n"
}

func (c *apiCanary) saveReceipt(workspace string) error {
	receipt := c.completed(c.slot)
	if c.slot == 1 {
		receipt += "restored " + c.starts[0].Format(time.RFC3339) + "\n"
	}
	return os.WriteFile(filepath.Join(workspace, apiCanaryReceipt), []byte(receipt), 0600)
}

func checkAPICanaryReply(terminal []byte) error {
	var response struct {
		Result     string `json:"result"`
		ModelUsage map[string]struct {
			OutputTokens int `json:"outputTokens"`
		} `json:"modelUsage"`
	}
	if err := json.Unmarshal(terminal, &response); err != nil || strings.TrimSpace(response.Result) != "CLAUDE_API_STATE_CANARY_OK" {
		return errors.New("unexpected Claude API canary result")
	}
	if len(response.ModelUsage) != 1 || response.ModelUsage[apiCanaryModel].OutputTokens <= 0 {
		return fmt.Errorf("canary requires Claude API output tokens from %s alone", apiCanaryModel)
	}
	return nil
}
