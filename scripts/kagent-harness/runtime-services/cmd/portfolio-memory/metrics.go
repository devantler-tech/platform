package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const prometheusQueryURL = "http://coroot-prometheus.observability.svc.cluster.local:9090/api/v1/query"

const apiServerMemoryExpression = `max(max_over_time(container_resources_memory_rss_bytes{container_id=~"/k8s/kube-system/kube-apiserver-[^/]+/kube-apiserver"}[%dm]))`

var errMetricsUnavailable = errors.New("the aggregate API server memory metric is unavailable")

type controlPlaneMetrics struct {
	client   *http.Client
	endpoint string
}

type controlPlaneMemoryWindow struct {
	End     time.Time `json:"end" jsonschema:"End of the observation window as an RFC3339 timestamp"`
	Minutes int       `json:"minutes" jsonschema:"Observation window in minutes, from 1 to 60"`
}

type controlPlaneMemoryPeak struct {
	Start        time.Time `json:"start"`
	End          time.Time `json:"end"`
	PeakRSSBytes uint64    `json:"peakRssBytes"`
}

func newControlPlaneMetrics() *controlPlaneMetrics {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &controlPlaneMetrics{
		endpoint: prometheusQueryURL,
		client: &http.Client{
			Transport: transport, Timeout: 5 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

func (metrics *controlPlaneMetrics) addTool(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        "read_api_server_memory",
		Description: "Read peak resident memory for Platform API servers over a historical window. Returns the aggregate peak across control-plane members and does not attest to scrape coverage.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, window controlPlaneMemoryWindow) (*mcp.CallToolResult, controlPlaneMemoryPeak, error) {
		peak, err := metrics.read(ctx, window)
		return nil, peak, err
	})
}

func (metrics *controlPlaneMetrics) read(ctx context.Context, window controlPlaneMemoryWindow) (controlPlaneMemoryPeak, error) {
	end := window.End.UTC().Truncate(time.Second)
	now := time.Now().UTC()
	if window.Minutes < 1 || window.Minutes > 60 || end.After(now) || end.Before(now.Add(-14*24*time.Hour)) {
		return controlPlaneMemoryPeak{}, errors.New("expected a 1 to 60 minute window ending within the past 14 days")
	}
	query := url.Values{
		"query": {fmt.Sprintf(apiServerMemoryExpression, window.Minutes)},
		"time":  {strconv.FormatInt(end.Unix(), 10)},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, metrics.endpoint+"?"+query.Encode(), nil)
	if err != nil {
		return controlPlaneMemoryPeak{}, errMetricsUnavailable
	}
	response, err := metrics.client.Do(request)
	if err != nil {
		return controlPlaneMemoryPeak{}, errMetricsUnavailable
	}
	defer func() { _ = response.Body.Close() }()

	body := &io.LimitedReader{R: response.Body, N: 16 << 10}
	decoder := json.NewDecoder(body)
	var result struct {
		Status   string
		Warnings []string
		Data     struct {
			ResultType string
			Result     []struct {
				Metric map[string]string
				Value  []json.RawMessage
			}
		}
	}
	if response.StatusCode != http.StatusOK || decoder.Decode(&result) != nil ||
		decoder.Decode(new(json.RawMessage)) != io.EOF || body.N == 0 ||
		result.Status != "success" || len(result.Warnings) != 0 ||
		result.Data.ResultType != "vector" || len(result.Data.Result) != 1 {
		return controlPlaneMemoryPeak{}, errMetricsUnavailable
	}
	sample := result.Data.Result[0]
	var timestamp int64
	var rss string
	if len(sample.Metric) != 0 || len(sample.Value) != 2 ||
		json.Unmarshal(sample.Value[0], &timestamp) != nil || timestamp != end.Unix() ||
		json.Unmarshal(sample.Value[1], &rss) != nil {
		return controlPlaneMemoryPeak{}, errMetricsUnavailable
	}
	peak, err := strconv.ParseUint(rss, 10, 64)
	if err != nil {
		return controlPlaneMemoryPeak{}, errMetricsUnavailable
	}
	return controlPlaneMemoryPeak{
		Start: end.Add(-time.Duration(window.Minutes) * time.Minute), End: end, PeakRSSBytes: peak,
	}, nil
}
