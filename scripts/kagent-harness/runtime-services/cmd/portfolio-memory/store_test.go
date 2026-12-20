package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/devantler-tech/platform/kagent-runtime-services/internal/actorauth"
	apiv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/api/v1"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

func TestSharedMemoryCrossesActorSessionsAndServerRestart(t *testing.T) {
	engineer := actorauth.Binding{Namespace: "agents", Agent: "agentic-engineer-claude-api", UID: "engineer-uid"}
	improver := actorauth.Binding{Namespace: "agents", Agent: "agent-improver-openai-subscription", UID: "improver-uid"}
	outsider := actorauth.Binding{Namespace: "agents", Agent: "unrelated", UID: "outsider-uid"}

	const engineerToken, improverToken, outsiderToken = "engineer-token", "improver-token", "outsider-token"
	const repositoryToken, replacementToken = "repository-token", "replacement-agent-token"
	const updatedToken = "engineer-updated-token"
	resolver := memoryFixtureResolver{
		engineerToken:   memoryFixtureIdentity(engineer, "engineer-scheduled-session"),
		improverToken:   memoryFixtureIdentity(improver, "fresh-improver-scheduled-session"),
		outsiderToken:   memoryFixtureIdentity(outsider, "other-session"),
		repositoryToken: memoryFixtureIdentity(engineer, "engineer-scheduled-session"),
	}
	approved := []actorauth.Binding{engineer, improver}
	otherScheduleTokens := map[string]string{"upgraded-engineer": updatedToken}
	updated := memoryFixtureIdentity(engineer, "upgraded-engineer-fresh-session")
	updated.RuntimeRevision = "engineer-updated-revision"
	resolver[updatedToken] = updated
	for _, name := range []string{
		"agent-improver-claude-api", "agentic-engineer-claude-subscription",
		"agent-improver-claude-subscription", "agentic-engineer-openai-subscription",
		"agentic-engineer-openai-api", "agent-improver-openai-api",
	} {
		binding := actorauth.Binding{Namespace: "agents", Agent: name, UID: name + "-uid"}
		token := name + "-token"
		otherScheduleTokens[name] = token
		resolver[token] = memoryFixtureIdentity(binding, name+"-fresh-session")
		approved = append(approved, binding)
	}
	replacement := engineer
	replacement.UID = "replacement-engineer-uid"
	resolver[replacementToken] = memoryFixtureIdentity(replacement, "replacement-session")
	store := openMemoryFixtureStore(t)
	var audit bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&audit, nil))
	start := func() *httptest.Server {
		t.Helper()
		handler, err := newPortfolioMemoryTool(resolver, func(_ context.Context, token string) bool {
			return resolver[token] != nil && token != repositoryToken
		}, approved, store, logger, nil)
		if err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(handler)
		t.Cleanup(server.Close)
		return server
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	writerServer := start()
	writer, err := memoryFixtureConnect(ctx, writerServer, engineerToken)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := writer.CallTool(ctx, &mcp.CallToolParams{
		Name:      "remember",
		Arguments: map[string]string{"key": "migration-proof-rollout", "summary": "fixture memory from the Engineer"},
	})
	if err != nil || saved.IsError {
		t.Fatalf("write failed: %v, %#v", err, saved)
	}
	unrelated, err := writer.CallTool(ctx, &mcp.CallToolParams{
		Name:      "remember",
		Arguments: map[string]string{"key": "other-project-notes", "summary": "different project"},
	})
	if err != nil || unrelated.IsError {
		t.Fatalf("unrelated fixture write failed: %v, %#v", err, unrelated)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	writerServer.Close()

	readerServer := start()
	reader, err := memoryFixtureConnect(ctx, readerServer, improverToken)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := reader.Close(); err != nil {
			t.Error(err)
		}
	}()
	discovery, err := reader.CallTool(ctx, &mcp.CallToolParams{
		Name: "search_notes", Arguments: map[string]string{"prefix": "migration-proof-"},
	})
	if err != nil || discovery.IsError {
		t.Fatalf("discovery failed: %v, %#v", err, discovery)
	}
	encodedDiscovery, err := json.Marshal(discovery.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var discoveryReceipt struct {
		Keys []string `json:"keys"`
	}
	if err := json.Unmarshal(encodedDiscovery, &discoveryReceipt); err != nil {
		t.Fatal(err)
	}
	if len(discoveryReceipt.Keys) != 1 || discoveryReceipt.Keys[0] != "migration-proof-rollout" {
		t.Fatalf("discovery did not return just the relevant note key: %+v", discoveryReceipt)
	}
	result, err := reader.CallTool(ctx, &mcp.CallToolParams{
		Name: "recall", Arguments: map[string]string{"key": discoveryReceipt.Keys[0]},
	})
	if err != nil || result.IsError {
		t.Fatalf("read failed: %v, %#v", err, result)
	}
	content, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var receipt struct {
		Summary string `json:"summary"`
		Session string `json:"sourceSession"`
	}
	if err := json.Unmarshal(content, &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.Summary != "fixture memory from the Engineer" || receipt.Session != "engineer-scheduled-session" {
		t.Fatalf("the fresh Improver did not receive the Engineer's persisted receipt: %+v", receipt)
	}

	retry, err := reader.CallTool(ctx, &mcp.CallToolParams{
		Name:      "remember",
		Arguments: map[string]string{"key": discoveryReceipt.Keys[0], "summary": receipt.Summary},
	})
	if err != nil || retry.IsError {
		t.Fatalf("an identical retry should return the existing receipt: %v, %#v", err, retry)
	}
	retryContent, err := json.Marshal(retry.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if string(retryContent) != string(content) {
		t.Fatal("retry changed the saved provenance")
	}
	conflict, err := reader.CallTool(ctx, &mcp.CallToolParams{
		Name:      "remember",
		Arguments: map[string]string{"key": discoveryReceipt.Keys[0], "summary": "different note for the same key"},
	})
	if err != nil || !conflict.IsError {
		t.Fatalf("writing a different note to the existing key should fail: %v, %#v", err, conflict)
	}

	for name, token := range otherScheduleTokens {
		t.Run(name, func(t *testing.T) {
			other, err := memoryFixtureConnect(ctx, readerServer, token)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := other.Close(); err != nil {
					t.Error(err)
				}
			}()
			result, err := other.CallTool(ctx, &mcp.CallToolParams{
				Name: "recall", Arguments: map[string]string{"key": discoveryReceipt.Keys[0]},
			})
			if err != nil || result.IsError {
				t.Fatalf("read failed: %v, %#v", err, result)
			}
			recall, err := json.Marshal(result.StructuredContent)
			if err != nil {
				t.Fatal(err)
			}
			if string(recall) != string(content) {
				t.Fatalf("the fresh Session did not recall the original note: %s", recall)
			}
		})
	}

	for _, test := range []struct{ name, token string }{
		{"unrelated Actor", outsiderToken},
		{"replacement Agent with the same name", replacementToken},
		{"different service audience", repositoryToken},
		{"anonymous", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			session, err := memoryFixtureConnect(ctx, readerServer, test.token)
			if err == nil {
				if err := session.Close(); err != nil {
					t.Error(err)
				}
				t.Fatal("actor gained access to memory")
			}
		})
	}

	type memoryAuditEvent struct {
		Operation     string `json:"operation"`
		Agent         string `json:"agent"`
		AgentUID      string `json:"agent_uid"`
		Revision      string `json:"revision"`
		Session       string `json:"session_id"`
		SourceAgent   string `json:"source_agent"`
		SourceSession string `json:"source_session_id"`
		KeyHash       string `json:"key_sha256"`
		NoteHash      string `json:"note_sha256"`
	}
	if bytes.Contains(audit.Bytes(), []byte(receipt.Summary)) ||
		bytes.Contains(audit.Bytes(), []byte(discoveryReceipt.Keys[0])) ||
		bytes.Contains(audit.Bytes(), []byte(engineerToken)) {
		t.Fatal("proof events exposed note content, key, or credentials")
	}
	expected := map[string]string{
		"engineer-scheduled-session":       "remember",
		"fresh-improver-scheduled-session": "recall",
	}
	for name := range otherScheduleTokens {
		expected[name+"-fresh-session"] = "recall"
	}
	keyHash := fmt.Sprintf("%x", sha256.Sum256([]byte(discoveryReceipt.Keys[0])))
	noteHash := fmt.Sprintf("%x", sha256.Sum256([]byte(receipt.Summary)))
	for _, line := range bytes.Split(bytes.TrimSpace(audit.Bytes()), []byte("\n")) {
		var event memoryAuditEvent
		if err := json.Unmarshal(line, &event); err != nil {
			t.Fatalf("invalid proof event: %v", err)
		}
		if expected[event.Session] != event.Operation || event.Operation == "" ||
			event.SourceAgent != "agents/"+engineer.Agent || event.SourceSession != receipt.Session ||
			event.KeyHash != keyHash || event.NoteHash != noteHash {
			t.Fatalf("unexpected or repeated shared memory proof event: %+v", event)
		}
		var matched bool
		for _, candidate := range resolver {
			agent := candidate.GetAgent()
			matched = matched || candidate.GetSessionId() == event.Session &&
				event.Agent == agent.GetNamespace()+"/"+agent.GetName() &&
				event.AgentUID == agent.GetUid() && event.Revision == candidate.GetRuntimeRevision()
		}
		if !matched {
			t.Fatalf("proof event did not use the verified Actor identity: %+v", event)
		}
		delete(expected, event.Session)
	}
	if len(expected) != 0 {
		t.Fatalf("missing shared-memory proof events: %v", expected)
	}
}

func openMemoryFixtureStore(t *testing.T) *os.Root {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return root
}

func TestMemoryStoreRejectsAnExternalSymlink(t *testing.T) {
	root := openMemoryFixtureStore(t)
	external := filepath.Join(t.TempDir(), "outside.json")
	if err := os.WriteFile(external, []byte(`{"key":"outside","summary":"do not read"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := root.Symlink(external, "outside.json"); err != nil {
		t.Fatal(err)
	}
	if _, err := readMemory(root, "outside"); err == nil {
		t.Fatal("an external symlink reached the shared memory reader")
	}
}

func TestMemorySearchPagesThroughAllMatchingNotes(t *testing.T) {
	root := openMemoryFixtureStore(t)
	const prefix = "project-handoff-"
	want := make([]string, 20)
	for i := len(want) - 1; i >= 0; i-- {
		key := fmt.Sprintf("%s%02d", prefix, i)
		want[i] = key
		if _, err := writeMemory(root, memoryReceipt{Key: key, Summary: "Retained project context"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := writeMemory(root, memoryReceipt{Key: "unrelated-note", Summary: "Different project"}); err != nil {
		t.Fatal(err)
	}
	first, err := findMemory(root, memorySearch{Prefix: prefix})
	if err != nil || !first.HasMore || !slices.Equal(first.Keys, want[:16]) {
		t.Fatalf("first page = %+v, %v", first, err)
	}
	next, err := findMemory(root, memorySearch{Prefix: prefix, After: first.Keys[15]})
	if err != nil || next.HasMore || !slices.Equal(next.Keys, want[16:]) {
		t.Fatalf("last page = %+v, %v", next, err)
	}
	if _, err := findMemory(root, memorySearch{Prefix: prefix, After: "unrelated-note"}); err == nil {
		t.Fatal("accepted a cursor from another prefix")
	}
}

func TestConcurrentMemoryWritersKeepOriginalProvenance(t *testing.T) {
	root := openMemoryFixtureStore(t)
	type result struct {
		note memoryReceipt
		err  error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	for _, writer := range []string{"engineering", "improvement"} {
		go func() {
			<-start
			note, err := writeMemory(root, memoryReceipt{
				Key: "shared-decision", Summary: writer, SourceAgent: "agents/" + writer, SourceSession: writer,
			})
			results <- result{note, err}
		}()
	}
	close(start)
	first, second := <-results, <-results
	if (first.err == nil) == (second.err == nil) {
		t.Fatal("expected exactly one writer to publish the shared note")
	}
	if first.err != nil {
		first = second
	}
	stored, err := readMemory(root, "shared-decision")
	if err != nil || stored != first.note {
		t.Fatalf("concurrent write changed the author of the published note: %v", err)
	}
}

func memoryFixtureIdentity(binding actorauth.Binding, session string) *apiv1.ResolveAgentIdentityResponse {
	return &apiv1.ResolveAgentIdentityResponse{
		Agent:     &apiv1.AgentIdentity{Namespace: binding.Namespace, Name: binding.Agent, Uid: binding.UID},
		SessionId: session, RuntimeRevision: binding.Agent + "-revision",
	}
}

type memoryFixtureResolver map[string]*apiv1.ResolveAgentIdentityResponse

func (f memoryFixtureResolver) ResolveAgentIdentity(ctx context.Context, _ *apiv1.ResolveAgentIdentityRequest, _ ...grpc.CallOption) (*apiv1.ResolveAgentIdentityResponse, error) {
	outgoing, _ := metadata.FromOutgoingContext(ctx)
	auth := outgoing.Get("authorization")
	if len(auth) == 1 {
		for token, actor := range f {
			if auth[0] == "Bearer "+token {
				return actor, nil
			}
		}
	}
	return nil, errors.New("unverified fixture Actor")
}

type memoryFixtureTransport struct {
	base  http.RoundTripper
	token string
}

func (transport memoryFixtureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	request := req.Clone(req.Context())
	if transport.token != "" {
		request.Header.Set("Authorization", "Bearer "+transport.token)
	}
	return transport.base.RoundTrip(request)
}

func memoryFixtureConnect(ctx context.Context, server *httptest.Server, token string) (*mcp.ClientSession, error) {
	client := mcp.NewClient(&mcp.Implementation{Name: "portfolio-memory-fixture", Version: "1"}, nil)
	httpClient := &http.Client{Transport: memoryFixtureTransport{base: server.Client().Transport, token: token}}
	return client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: server.URL + "/mcp", HTTPClient: httpClient, MaxRetries: -1, DisableStandaloneSSE: true,
	}, nil)
}
