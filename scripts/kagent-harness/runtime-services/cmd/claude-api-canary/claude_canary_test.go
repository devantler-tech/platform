package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/devantler-tech/platform/kagent-runtime-services/internal/actorauth"
	apiv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/api/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestNativeClaudeCanaryBindsBothSlotsAndRestoresReceipt(t *testing.T) {
	var logged bytes.Buffer

	const prompt = "Reply with CLAUDE_API_STATE_CANARY_OK exactly. Do not use any tools."
	const secondID = "019a4620-b570-4f70-8ca9-c4f3e51a0ce2"
	first := time.Date(2026, 12, 5, 11, 7, 0, 0, time.UTC)
	second := first.Add(12 * time.Minute)
	now := second.Add(5 * time.Second)
	clock := func() time.Time { return now }
	actor := actorauth.Binding{Namespace: "agentic-engineer", Agent: "agent-improver-claude-api", UID: "agent-uid", Revision: "native-revision"}
	token1 := actorTokenFixture(t, "kagent-agent-info", "claude-api-scheduled-canary")
	token2 := actorTokenFixture(t, "kagent-agent-info", "claude-api-scheduled-canary")
	otherAudience := actorTokenFixture(t, "kagent-agent-info", "codex-scheduled-canary")
	launch := func(id, session string, at time.Time) *apiv1.ScheduledRunExecution {
		return &apiv1.ScheduledRunExecution{
			Id: id, SessionId: session, ScheduledRunId: "scheduled-only", Creator: "approved-owner", Prompt: prompt,
			Trigger:  &apiv1.ScheduledRunExecution_ScheduledTime{ScheduledTime: timestamppb.New(at)},
			Deadline: timestamppb.New(at.Add(3 * time.Minute)), State: apiv1.ScheduledRunExecutionState_SCHEDULED_RUN_EXECUTION_STATE_RUNNING,
		}
	}
	firstRun := launch(fixtureExecutionID, "first-session", first)
	secondRun := launch(secondID, "second-session", second)
	reader := &fixtureSchedule{t: t, response: &apiv1.ListScheduledRunExecutionsResponse{Executions: []*apiv1.ScheduledRunExecution{secondRun, firstRun}}}
	g := gate{
		actors: fixtureActorResolver{
			token1:        fixtureIdentity(actor, "first-session"),
			token2:        fixtureIdentity(actor, "second-session"),
			otherAudience: fixtureIdentity(actor, "first-session"),
		},
		verifyActor: func(_ context.Context, token string) bool {
			return token == token1 || token == token2
		},
		schedules: reader,
		bindings: []scheduleBinding{
			{actor.Namespace, actor.Agent, actor.UID, actor.Revision, "approved-owner", "scheduled-only", sha256.Sum256([]byte(prompt)), first},
			{actor.Namespace, actor.Agent, actor.UID, actor.Revision, "approved-owner", "scheduled-only", sha256.Sum256([]byte(prompt)), second},
		},
	}
	var sent atomic.Int32
	var wrongModel atomic.Bool
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/v1/messages" || r.Header.Get("Authorization") != "" ||
			r.Header.Get("X-Api-Key") != "" || r.Header.Get("Anthropic-Version") == "" {
			t.Error("the WIF proxy request did not use the fixed path and isolated headers")
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		if !strings.Contains(string(body), `"model":"claude-opus-5-5"`) || !strings.Contains(string(body), `"max_tokens":256`) ||
			strings.Contains(string(body), "other metadata") || strings.Contains(string(body), "x-api-key") {
			t.Error("provider received anything other than the fixed request")
		}
		w.Header().Set("Content-Type", "application/json")
		model := "claude-opus-5-5"
		if wrongModel.Load() {
			model = "unexpected-model"
		}
		_, _ = io.WriteString(w, `{"id":"msg_synthetic","type":"message","role":"assistant","model":"`+model+`","content":[{"type":"text","text":"CLAUDE_API_STATE_CANARY_OK"}],"stop_reason":"end_turn","usage":{"output_tokens":8}}`)
	}))
	defer service.Close()
	upstream, err := newClaudeMessagesSender(service.URL)
	if err != nil {
		t.Fatal(err)
	}
	open := func(dir string, receiptLog io.Writer) (http.Handler, *os.Root) {
		t.Helper()
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		h, err := g.claudeCanaryHandler(root, func() time.Time { return clock() }, upstream, receiptLog)
		if err != nil {
			_ = root.Close()
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = root.Close() })
		return h, root
	}
	dir := t.TempDir()
	h, root := open(dir, &logged)
	call := func(h http.Handler, token, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		req.Header.Set("X-Api-Key", token)
		req.Header.Set("Content-Type", "application/json")
		res := httptest.NewRecorder()
		h.ServeHTTP(res, req)
		return res
	}
	runMessages := func(h http.Handler, token string) {
		t.Helper()
		server := httptest.NewServer(h)
		defer server.Close()
		t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
		// Use the same Messages client and credential header as kagent's native
		// Anthropic driver without importing the other providers into this module.
		client := anthropic.NewClient(
			option.WithAPIKey(token), option.WithBaseURL(server.URL),
			option.WithHTTPClient(server.Client()), option.WithMaxRetries(0),
		)
		response, err := client.Messages.New(t.Context(), anthropic.MessageNewParams{
			Model: "claude-opus-5-5", MaxTokens: 256,
			Messages: []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock(prompt))},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(response.Content) != 1 || response.Content[0].Text != claudeCanaryMarker ||
			response.Usage.OutputTokens != 8 {
			t.Fatal("the Anthropic Messages client did not receive the verified terminal result")
		}
	}
	body := `{"model":"claude-opus-5-5","max_tokens":256,"messages":[{"role":"user","content":[{"type":"text","text":"` + prompt + `"}]}],"system":[{"type":"text","text":"other metadata"}]}`
	if res := call(h, token2, body); res.Code != http.StatusConflict || sent.Load() != 0 {
		t.Fatal("second slot admitted without first receipt")
	}
	now = first.Add(5 * time.Second)
	if res := call(h, otherAudience, body); res.Code != http.StatusForbidden || sent.Load() != 0 {
		t.Fatal("accepted the wrong token audience")
	}
	if res := call(h, token1, strings.Replace(body, "256", "300", 1)); res.Code != http.StatusBadRequest || sent.Load() != 0 {
		t.Fatal("accepted an unapproved output budget")
	}
	runMessages(h, token1)
	if res := call(h, token1, body); res.Code != http.StatusConflict || sent.Load() != 1 {
		t.Fatal("retry called the model")
	}
	if err := root.Close(); err != nil {
		t.Fatal(err)
	}
	h, root = open(dir, &logged)
	now = second.Add(8 * time.Second)
	if res := call(h, token2, body); res.Code != http.StatusConflict || sent.Load() != 1 {
		t.Fatal("used the first receipt before the first scheduler run succeeded")
	}
	firstRun.State = apiv1.ScheduledRunExecutionState_SCHEDULED_RUN_EXECUTION_STATE_SUCCEEDED
	firstRun.CompletedAt = timestamppb.New(first.Add(10 * time.Second))
	runMessages(h, token2)
	if sent.Load() != 2 {
		t.Fatal("expected exactly two model requests")
	}
	record, err := root.Open("claude-canary-2-completed")
	if err != nil {
		t.Fatal(err)
	}
	payload, err := io.ReadAll(record)
	if closeErr := record.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != nil || !strings.Contains(string(payload), `"restoredExecutionId":"`+fixtureExecutionID+`"`) {
		t.Fatal("second receipt does not identify the original restored execution")
	}

	failed, failedRoot := open(t.TempDir(), &logged)
	now = first.Add(5 * time.Second)
	firstRun.State = apiv1.ScheduledRunExecutionState_SCHEDULED_RUN_EXECUTION_STATE_RUNNING
	firstRun.CompletedAt = nil
	wrongModel.Store(true)
	if res := call(failed, token1, body); res.Code != http.StatusBadGateway || sent.Load() != 3 {
		t.Fatal("unexpected provider model was not rejected after one attempt")
	}
	if _, err := failedRoot.Stat("claude-canary-1-completed"); !os.IsNotExist(err) {
		t.Fatal("a provider mismatch created a successful receipt")
	}
	if res := call(failed, token1, body); res.Code != http.StatusConflict || sent.Load() != 3 {
		t.Fatal("the failed attempt was allowed to retry")
	}
	now = second.Add(5 * time.Second)
	if res := call(failed, token2, body); res.Code != http.StatusConflict || sent.Load() != 3 {
		t.Fatal("the second slot used an unproven first attempt")
	}

	expired, expiredRoot := open(t.TempDir(), &logged)
	now = first.Add(5 * time.Second)
	wrongModel.Store(false)
	clock = func() time.Time {
		if _, err := expiredRoot.Stat("claude-canary-1-attempted"); err == nil {
			return first.Add(claudeCanaryWindow)
		}
		return now
	}
	if res := call(expired, token1, body); res.Code != http.StatusGatewayTimeout || sent.Load() != 3 {
		t.Fatal("admitted a provider request after the slot expired during its durable reservation")
	}

	closedLog, err := os.CreateTemp(t.TempDir(), "canary-receipt-log-*")
	if err != nil {
		t.Fatal(err)
	}
	if err := closedLog.Close(); err != nil {
		t.Fatal(err)
	}
	clock = func() time.Time { return now }
	logFailure, logFailureRoot := open(t.TempDir(), closedLog)
	if res := call(logFailure, token1, body); res.Code != http.StatusInternalServerError || !strings.Contains(res.Body.String(), "canary receipt publication failed") || sent.Load() != 4 {
		t.Fatalf("receipt write failure reported HTTP %d after %d model calls", res.Code, sent.Load())
	}
	if _, err := logFailureRoot.Stat("claude-canary-1-completed"); err != nil {
		t.Fatalf("receipt log failure lost the durable completion record: %v", err)
	}
	if res := call(logFailure, token1, body); res.Code != http.StatusConflict || sent.Load() != 4 {
		t.Fatal("receipt log failure allowed a repeated model call")
	}
	firstRun.State = apiv1.ScheduledRunExecutionState_SCHEDULED_RUN_EXECUTION_STATE_FAILED
	firstRun.CompletedAt = timestamppb.New(first.Add(10 * time.Second))
	now = second.Add(5 * time.Second)
	if res := call(logFailure, token2, body); res.Code != http.StatusConflict || sent.Load() != 4 {
		t.Fatal("the second slot used a completed receipt from a failed scheduler run")
	}

	type logReceipt struct {
		Time                time.Time `json:"time"`
		Level               string    `json:"level"`
		Message             string    `json:"msg"`
		Slot                int       `json:"slot"`
		ScheduledFor        time.Time `json:"scheduled_for"`
		ExecutionID         string    `json:"execution_id"`
		Model               string    `json:"model"`
		OutputTokens        int       `json:"output_tokens"`
		RestoredExecutionID string    `json:"restored_execution_id"`
	}
	decoder := json.NewDecoder(&logged)
	decoder.DisallowUnknownFields()
	for _, want := range []logReceipt{
		{Slot: 1, ScheduledFor: first, ExecutionID: fixtureExecutionID},
		{Slot: 2, ScheduledFor: second, ExecutionID: secondID, RestoredExecutionID: fixtureExecutionID},
	} {
		var got logReceipt
		if err := decoder.Decode(&got); err != nil {
			t.Fatalf("read successful slot %d receipt log: %v", want.Slot, err)
		}
		if got.Message != "Claude API canary receipt" || got.Level != "INFO" || got.Slot != want.Slot ||
			!got.ScheduledFor.Equal(want.ScheduledFor) || got.ExecutionID != want.ExecutionID ||
			got.Model != claudeCanaryModel || got.OutputTokens != 8 || got.RestoredExecutionID != want.RestoredExecutionID {
			t.Errorf("unexpected receipt log for slot %d: %+v", want.Slot, got)
		}
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		t.Fatal("a rejected, expired, or failed request produced an extra receipt log")
	}
}

func TestClaudeMessagesSenderRefusesProviderRedirect(t *testing.T) {
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/outside-messages", http.StatusTemporaryRedirect)
		if r.URL.Path != "/v1/messages" {
			t.Error("the provider client followed a redirect")
		}
	}))
	defer redirect.Close()
	send, err := newClaudeMessagesSender(redirect.URL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := send(t.Context(), []byte("{}")); err == nil {
		t.Fatal("a provider redirect was accepted")
	}
}
