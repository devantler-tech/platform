package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/devantler-tech/platform/kagent-runtime-services/internal/actorauth"
	apiv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/api/v1"
	"google.golang.org/grpc/metadata"
)

const (
	claudeCanaryAudience = "claude-api-scheduled-canary"
	claudeCanaryMarker   = "CLAUDE_API_STATE_CANARY_OK"
	claudeCanaryPrompt   = "Reply with " + claudeCanaryMarker + " exactly. Do not use any tools."
	claudeCanaryModel    = "claude-opus-5-5"
	claudeCanaryWindow   = 3 * time.Minute
)

type claudeCanaryText struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type claudeCanaryMessage struct {
	Role    string             `json:"role"`
	Content []claudeCanaryText `json:"content"`
}

type claudeCanaryRequest struct {
	Model     string                `json:"model"`
	MaxTokens int                   `json:"max_tokens"`
	Messages  []claudeCanaryMessage `json:"messages"`
	Stream    bool                  `json:"stream,omitempty"`
	Tools     []json.RawMessage     `json:"tools,omitempty"`
	Effort    map[string]string     `json:"output_config,omitempty"`
}

type claudeCanaryReceipt struct {
	permit
	Model               string `json:"model"`
	OutputTokens        int    `json:"outputTokens"`
	RestoredExecutionID string `json:"restoredExecutionId,omitempty"`
}

// The sender only gets the fixed Messages request. The caller's token and
// headers do not follow it to the workload-identity proxy.
func (g gate) claudeCanaryHandler(approval *os.Root, clock func() time.Time, send func(context.Context, []byte) ([]byte, error), receiptLog io.Writer) (http.Handler, error) {
	if approval == nil || clock == nil || send == nil || receiptLog == nil || g.actors == nil || g.verifyActor == nil || g.schedules == nil || len(g.bindings) != 2 {
		return nil, errors.New("the Claude API canary requires two bindings and a private receipt store")
	}
	first, second := g.bindings[0], g.bindings[1]
	if first.actor() != second.actor() || !first.actor().Valid() || first.namespace != "agentic-engineer" ||
		first.agent != "agent-improver-claude-api" || first.owner == "" || first.owner != second.owner ||
		first.scheduleID == "" || first.scheduleID != second.scheduleID ||
		first.promptHash != sha256.Sum256([]byte(claudeCanaryPrompt)) || second.promptHash != first.promptHash ||
		first.scheduledFor.IsZero() || !first.scheduledFor.Equal(first.scheduledFor.Truncate(time.Minute)) ||
		!second.scheduledFor.Equal(second.scheduledFor.Truncate(time.Minute)) ||
		!first.scheduledFor.Truncate(time.Hour).Equal(second.scheduledFor.Truncate(time.Hour)) ||
		second.scheduledFor.Sub(first.scheduledFor) < claudeCanaryWindow {
		return nil, errors.New("expected two UTC slots for the same approved Claude API Improver")
	}

	receiptHandler := slog.NewJSONHandler(receiptLog, nil)
	fixed := claudeCanaryRequest{
		Model: claudeCanaryModel, MaxTokens: 256,
		Messages: []claudeCanaryMessage{{Role: "user", Content: []claudeCanaryText{{Type: "text", Text: claudeCanaryPrompt}}}},
		Effort:   map[string]string{"effort": "low"},
	}
	wire, err := json.Marshal(fixed)
	if err != nil {
		return nil, err
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodPost || r.URL.EscapedPath() != "/v1/messages" || r.URL.RawQuery != "" || r.URL.ForceQuery {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		keys := r.Header.Values("X-Api-Key")
		if len(keys) != 1 || r.Header.Get("Authorization") != "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if !validClaudeCanaryRequest(w, r.Body) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		now := clock()
		slot := first
		index := 1
		if !now.Before(second.scheduledFor) {
			slot, index = second, 2
		}
		if now.Before(slot.scheduledFor) || !now.Before(slot.scheduledFor.Add(claudeCanaryWindow)) {
			w.WriteHeader(http.StatusForbidden)
			return
		}

		lookup, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		identity := actorauth.Resolve(lookup, g.actors, g.verifyActor, keys[0])
		if !slot.actor().Matches(identity) {
			cancel()
			w.WriteHeader(http.StatusForbidden)
			return
		}
		readContext := metadata.NewOutgoingContext(lookup, metadata.MD{})
		history, err := g.schedules.ListScheduledRunExecutions(readContext, &apiv1.ListScheduledRunExecutionsRequest{
			ScheduledRunId: slot.scheduleID, Page: &apiv1.PageRequest{Limit: 20},
		})
		cancel()
		if err != nil {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		executions := history.GetExecutions()
		var firing *apiv1.ScheduledRunExecution
		for _, execution := range executions {
			if !slot.permitsExecution(execution, identity.GetSessionId(), now) || !validExecutionID(execution.GetId()) {
				continue
			}
			if firing != nil {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			firing = execution
		}
		if firing == nil {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		limit := slot.scheduledFor.Add(claudeCanaryWindow)
		if scheduledDeadline := firing.GetDeadline().AsTime(); scheduledDeadline.Before(limit) {
			limit = scheduledDeadline
		}
		if !clock().Before(limit) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		record := claudeCanaryReceipt{permit: permit{ExecutionID: firing.GetId(), SessionID: firing.GetSessionId()}}
		if index == 2 {
			record.RestoredExecutionID = restoredClaudeCanary(approval, first, executions, second.scheduledFor)
			if record.RestoredExecutionID == "" {
				w.WriteHeader(http.StatusConflict)
				return
			}
		}

		attempt, err := json.Marshal(record.permit)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if err := saveCanaryRecord(approval, claudeCanaryRecordName(index, "attempted"), attempt); err != nil {
			if errors.Is(err, os.ErrExist) {
				w.WriteHeader(http.StatusConflict)
			} else {
				w.WriteHeader(http.StatusInternalServerError)
			}
			return
		}
		// The receipt sync can take time. Recalculate the allowed duration
		// after it completes so the reservation cannot extend the window.
		remaining := limit.Sub(clock())
		if remaining <= 0 {
			w.WriteHeader(http.StatusGatewayTimeout)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), remaining)
		defer cancel()
		reply, err := send(ctx, bytes.Clone(wire))
		if err != nil || ctx.Err() != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		record.Model, record.OutputTokens = verifyClaudeCanaryReply(reply)
		if record.Model == "" {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		saved, err := json.Marshal(record)
		if err != nil || saveCanaryRecord(approval, claudeCanaryRecordName(index, "completed"), saved) != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		event := slog.NewRecord(time.Now().UTC(), slog.LevelInfo, "Claude API canary receipt", 0)
		event.AddAttrs(
			slog.Int("slot", index),
			slog.Time("scheduled_for", slot.scheduledFor),
			slog.String("execution_id", record.ExecutionID),
			slog.String("model", record.Model),
			slog.Int("output_tokens", record.OutputTokens),
			slog.String("restored_execution_id", record.RestoredExecutionID),
		)
		if err := receiptHandler.Handle(r.Context(), event); err != nil {
			http.Error(w, "canary receipt publication failed", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(reply)
	}), nil
}

func (b scheduleBinding) actor() actorauth.Binding {
	return actorauth.Binding{Namespace: b.namespace, Agent: b.agent, UID: b.agentUID, Revision: b.revision}
}

func validClaudeCanaryRequest(w http.ResponseWriter, body io.ReadCloser) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, body, 16<<10))
	var request claudeCanaryRequest
	if decoder.Decode(&request) != nil || request.Model != claudeCanaryModel || request.MaxTokens != 256 ||
		request.Stream || len(request.Tools) != 0 || len(request.Messages) != 1 {
		return false
	}
	message := request.Messages[0]
	if message.Role != "user" || len(message.Content) != 1 || message.Content[0] != (claudeCanaryText{Type: "text", Text: claudeCanaryPrompt}) {
		return false
	}
	return decoder.Decode(new(json.RawMessage)) == io.EOF
}

func restoredClaudeCanary(approval *os.Root, first scheduleBinding, executions []*apiv1.ScheduledRunExecution, second time.Time) string {
	file, err := approval.Open(claudeCanaryRecordName(1, "completed"))
	if err != nil {
		return ""
	}
	var receipt claudeCanaryReceipt
	limited := &io.LimitedReader{R: file, N: 2049}
	decoder := json.NewDecoder(limited)
	readErr := decoder.Decode(&receipt)
	if readErr == nil && (decoder.Decode(new(json.RawMessage)) != io.EOF || limited.N == 0) {
		readErr = errors.New("invalid canary receipt record")
	}
	if errors.Join(readErr, file.Close()) != nil ||
		receipt.Model != claudeCanaryModel || receipt.OutputTokens <= 0 || receipt.OutputTokens > 256 ||
		!validExecutionID(receipt.ExecutionID) {
		return ""
	}
	for _, execution := range executions {
		completed := execution.GetCompletedAt()
		if execution.GetId() == receipt.ExecutionID && execution.GetSessionId() == receipt.SessionID &&
			execution.GetScheduledRunId() == first.scheduleID && execution.GetCreator() == first.owner &&
			execution.GetState() == apiv1.ScheduledRunExecutionState_SCHEDULED_RUN_EXECUTION_STATE_SUCCEEDED &&
			execution.GetScheduledTime() != nil && execution.GetScheduledTime().AsTime().Equal(first.scheduledFor) &&
			sha256.Sum256([]byte(execution.GetPrompt())) == first.promptHash &&
			completed != nil && completed.CheckValid() == nil && !completed.AsTime().Before(first.scheduledFor) &&
			!completed.AsTime().After(first.scheduledFor.Add(claudeCanaryWindow)) && completed.AsTime().Before(second) {
			return receipt.ExecutionID
		}
	}
	return ""
}

func claudeCanaryRecordName(index int, status string) string {
	return fmt.Sprintf("claude-canary-%d-%s", index, status)
}

func verifyClaudeCanaryReply(payload []byte) (string, int) {
	var reply struct {
		Model      string             `json:"model"`
		StopReason string             `json:"stop_reason"`
		Content    []claudeCanaryText `json:"content"`
		Usage      struct {
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if len(payload) > 64<<10 || json.Unmarshal(payload, &reply) != nil || reply.Model != claudeCanaryModel ||
		reply.StopReason != "end_turn" || reply.Usage.OutputTokens <= 0 || reply.Usage.OutputTokens > 256 {
		return "", 0
	}
	var text strings.Builder
	for _, block := range reply.Content {
		switch block.Type {
		case "text":
			text.WriteString(block.Text)
		case "thinking", "redacted_thinking":
		default:
			return "", 0
		}
	}
	if strings.TrimSpace(text.String()) != claudeCanaryMarker {
		return "", 0
	}
	return reply.Model, reply.Usage.OutputTokens
}

func newClaudeMessagesSender(proxyOrigin string) (func(context.Context, []byte) ([]byte, error), error) {
	endpoint, err := url.Parse(proxyOrigin)
	if err != nil || (endpoint.Scheme != "https" && endpoint.Scheme != "http") || endpoint.Hostname() == "" ||
		endpoint.User != nil || endpoint.RawQuery != "" || endpoint.ForceQuery || endpoint.Fragment != "" ||
		endpoint.RawPath != "" || (endpoint.Path != "" && endpoint.Path != "/") {
		return nil, errors.New("expected the private Messages proxy origin")
	}
	endpoint.Path = "/v1/messages"
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return func(ctx context.Context, payload []byte) ([]byte, error) {
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), bytes.NewReader(payload))
		if err != nil {
			return nil, errors.New("cannot construct the fixed Messages request")
		}
		request.GetBody = nil
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json")
		request.Header.Set("Anthropic-Version", "2023-06-01")
		response, err := client.Do(request)
		if err != nil {
			return nil, errors.New("the private Messages proxy is unavailable")
		}
		// The response is read-only. Report the read error, if any.
		defer func() { _ = response.Body.Close() }()
		mediaType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
		if response.StatusCode != http.StatusOK || err != nil || mediaType != "application/json" {
			return nil, errors.New("the private Messages proxy did not return a successful JSON response")
		}
		const limit = 64 << 10
		reply, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
		if err != nil || len(reply) > limit {
			return nil, errors.New("the private Messages response exceeded the canary bound or could not be read")
		}
		return reply, nil
	}, nil
}
