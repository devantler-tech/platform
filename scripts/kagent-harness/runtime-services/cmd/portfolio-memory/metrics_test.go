package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devantler-tech/platform/kagent-runtime-services/internal/actorauth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestControlPlaneMetricsThroughAuthorizedMCP(t *testing.T) {
	end := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	window := controlPlaneMemoryWindow{End: end, Minutes: 15}
	var queries atomic.Int32
	var withLabels atomic.Bool
	prometheus := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries.Add(1)
		query := r.URL.Query()
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/query" || r.Header.Get("Authorization") != "" ||
			len(query) != 2 || query.Get("time") != strconv.FormatInt(end.Unix(), 10) ||
			query.Get("query") != `max(max_over_time(container_resources_memory_rss_bytes{container_id=~"/k8s/kube-system/kube-apiserver-[^/]+/kube-apiserver"}[15m]))` {
			t.Errorf("unexpected request to the metrics backend: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		labels := "{}"
		if withLabels.Load() {
			labels = `{"unexpected":"fixture-label"}`
		}
		_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":%s,"value":[%d,"128000000"]}]}}`, labels, end.Unix())
	}))
	t.Cleanup(prometheus.Close)
	metrics := &controlPlaneMetrics{client: prometheus.Client(), endpoint: prometheus.URL + "/api/v1/query"}

	const readerToken, otherToken = "metrics-reader-fixture", "other-actor-fixture"
	reader := actorauth.Binding{Namespace: "agents", Agent: "scheduled-codex", UID: "reader-uid"}
	other := actorauth.Binding{Namespace: "agents", Agent: "unrelated", UID: "other-uid"}
	resolver := memoryFixtureResolver{
		readerToken: memoryFixtureIdentity(reader, "scheduled-session"),
		otherToken:  memoryFixtureIdentity(other, "unrelated-session"),
	}
	store := openMemoryFixtureStore(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	handler, err := newPortfolioMemoryTool(resolver, func(_ context.Context, token string) bool {
		return resolver[token] != nil
	}, []actorauth.Binding{reader}, store, logger, metrics)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if unauthorized, err := memoryFixtureConnect(ctx, server, otherToken); err == nil {
		_ = unauthorized.Close()
		t.Fatal("an unrelated Actor discovered the metrics tool")
	}
	session, err := memoryFixtureConnect(ctx, server, readerToken)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close() }()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "read_api_server_memory", Arguments: window})
	if err != nil || result.IsError {
		t.Fatalf("authorized historical query failed: %v, %#v", err, result)
	}
	receipt, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var peak controlPlaneMemoryPeak
	if err := json.Unmarshal(receipt, &peak); err != nil ||
		!peak.End.Equal(end) || !peak.Start.Equal(end.Add(-15*time.Minute)) || peak.PeakRSSBytes != 128000000 {
		t.Fatalf("unexpected aggregate receipt: %s", receipt)
	}
	for _, request := range []*mcp.CallToolParams{
		{Name: "resolve_alerts", Arguments: map[string]string{"id": "fictional-alert"}},
		{Name: "read_api_server_memory", Arguments: map[string]any{"end": end, "minutes": 15, "query": "other_metric"}},
		{Name: "read_api_server_memory", Arguments: controlPlaneMemoryWindow{End: end, Minutes: 61}},
	} {
		result, err := session.CallTool(ctx, request)
		if err == nil && !result.IsError {
			t.Errorf("%s unexpectedly accepted the request", request.Name)
		}
	}
	if got := queries.Load(); got != 1 {
		t.Fatalf("invalid requests reached the metrics backend: %d total calls", got)
	}
	withLabels.Store(true)
	result, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "read_api_server_memory", Arguments: window})
	if err == nil && !result.IsError {
		t.Fatal("an unaggregated response was accepted")
	}
}
