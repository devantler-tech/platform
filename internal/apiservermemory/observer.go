// Package apiservermemory verifies the fixed post-rollout comparison for Platform issue #6931.
package apiservermemory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// ControlPlanePath identifies the control-plane members in the comparison.
	ControlPlanePath = "/api/v1/nodes?labelSelector=node-role.kubernetes.io%2Fcontrol-plane"
	// QueryPath is the Prometheus endpoint for the fixed historical query.
	QueryPath         = "/api/v1/query"
	apiServerMetric   = "container_resources_memory_rss_bytes"
	availableMetric   = "node_resources_memory_available_bytes"
	maximumGapSeconds = 60
	// MaxResponseBytes caps each read from the observation transport.
	MaxResponseBytes       = 8 * 1024 * 1024
	apiServerContainerPath = "/k8s/kube-system/kube-apiserver-"
)

var (
	machinePattern = regexp.MustCompile("^[0-9a-f]{32}$")
	windowStart    = time.Date(2026, 12, 2, 0, 1, 13, 0, time.UTC)
	errEvidence    = errors.New("incomplete or invalid evidence")
)

type readAPI func(context.Context, string) ([]byte, error)

// Observation contains the verified memory extrema and sample coverage for the fixed window.
type Observation struct {
	SourceSHA                 string    `json:"source_sha"`
	WindowStart               time.Time `json:"window_start"`
	WindowEnd                 time.Time `json:"window_end"`
	Members                   int       `json:"control_plane_members"`
	APIServerPeakRSSBytes     uint64    `json:"api_server_peak_rss_bytes"`
	MinimumNodeAvailableBytes uint64    `json:"minimum_node_available_bytes"`
	MaximumSampleGapSeconds   float64   `json:"maximum_sample_gap_seconds"`
}

func controlPlaneMembers(data []byte) (map[string]string, error) {
	var list struct {
		APIVersion string
		Kind       string
		Metadata   struct{ Continue string }
		Items      []struct {
			Metadata struct{ Name string }
			Status   struct{ NodeInfo struct{ MachineID string } }
		}
	}
	if err := json.Unmarshal(data, &list); err != nil || list.APIVersion != "v1" ||
		list.Kind != "NodeList" || list.Metadata.Continue != "" || len(list.Items) == 0 {
		return nil, errEvidence
	}
	members := make(map[string]string, len(list.Items))
	names := make(map[string]bool, len(list.Items))
	for _, item := range list.Items {
		id, name := item.Status.NodeInfo.MachineID, item.Metadata.Name
		if !machinePattern.MatchString(id) || name == "" || names[name] || members[id] != "" {
			return nil, errEvidence
		}
		members[id] = apiServerContainerPath + name + "/kube-apiserver"
		names[name] = true
	}
	return members, nil
}

type metricSummary struct {
	minimum, maximum uint64
	maximumGap       float64
}

type metricSeries struct {
	Metric map[string]string
	Values [][]json.RawMessage
}

func parseSample(pair []json.RawMessage) (float64, uint64, error) {
	var timestamp float64
	var raw string
	if len(pair) != 2 || json.Unmarshal(pair[0], &timestamp) != nil || json.Unmarshal(pair[1], &raw) != nil {
		return 0, 0, errEvidence
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(value) || value < 0 || value >= 1<<53 || math.Trunc(value) != value {
		return 0, 0, errEvidence
	}
	return timestamp, uint64(value), nil
}

func summarizeSeries(series metricSeries, start, end time.Time) (metricSummary, error) {
	result := metricSummary{minimum: math.MaxUint64}
	previous, limit := float64(start.Unix()), float64(end.Unix())
	for index, pair := range series.Values {
		timestamp, value, err := parseSample(pair)
		if err != nil || timestamp < previous || timestamp > limit || (index > 0 && timestamp == previous) {
			return metricSummary{}, errEvidence
		}
		result.maximumGap = max(result.maximumGap, timestamp-previous)
		result.minimum = min(result.minimum, value)
		result.maximum = max(result.maximum, value)
		previous = timestamp
	}
	result.maximumGap = max(result.maximumGap, limit-previous)
	if len(series.Values) == 0 || result.maximumGap > maximumGapSeconds {
		return metricSummary{}, errEvidence
	}
	return result, nil
}

func summarize(data []byte, metric string, members map[string]string, start, end time.Time) (metricSummary, error) {
	var response struct {
		Status   string
		Warnings []string
		Data     struct {
			ResultType string
			Result     []metricSeries
		}
	}
	if err := json.Unmarshal(data, &response); err != nil || response.Status != "success" ||
		len(response.Warnings) != 0 || response.Data.ResultType != "matrix" ||
		len(response.Data.Result) != len(members) {
		return metricSummary{}, errEvidence
	}
	seen := make(map[string]bool, len(members))
	result := metricSummary{minimum: math.MaxUint64}
	for _, series := range response.Data.Result {
		id := series.Metric["machine_id"]
		container, expected := members[id]
		if metric == availableMetric {
			container = ""
		}
		if !expected || seen[id] || series.Metric["__name__"] != metric || series.Metric["container_id"] != container {
			return metricSummary{}, errEvidence
		}
		read, err := summarizeSeries(series, start, end)
		if err != nil {
			return metricSummary{}, err
		}
		result.minimum = min(result.minimum, read.minimum)
		result.maximum = max(result.maximum, read.maximum)
		result.maximumGap = max(result.maximumGap, read.maximumGap)
		seen[id] = true
	}
	return result, nil
}

func readMetric(ctx context.Context, read readAPI, metric, selector string,
	members map[string]string, start, end time.Time,
) (metricSummary, error) {
	// An instant range-vector query returns raw samples and their original timestamps.
	// A query_range call resamples, which could conceal a scrape gap.
	query := fmt.Sprintf("%s%s[%ds]", metric, selector, int64(end.Sub(start)/time.Second))
	params := url.Values{"query": {query}, "time": {strconv.FormatInt(end.Unix(), 10)}}
	data, err := read(ctx, QueryPath+"?"+params.Encode())
	if err != nil {
		return metricSummary{}, errEvidence
	}
	return summarize(data, metric, members, start, end)
}

func observe(ctx context.Context, read readAPI, start, end time.Time) (Observation, error) {
	data, err := read(ctx, ControlPlanePath)
	if err != nil {
		return Observation{}, errors.New("control-plane-inventory")
	}
	members, err := controlPlaneMembers(data)
	if err != nil {
		return Observation{}, errors.New("control-plane-inventory")
	}

	rss, err := readMetric(ctx, read, apiServerMetric,
		"{container_id=~\""+apiServerContainerPath+"[^/]+/kube-apiserver\"}", members, start, end)
	if err != nil {
		return Observation{}, errors.New("api-server-memory-history")
	}
	ids := make([]string, 0, len(members))
	for id := range members {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	available, err := readMetric(ctx, read, availableMetric,
		"{machine_id=~\""+strings.Join(ids, "|")+"\"}", members, start, end)
	if err != nil {
		return Observation{}, errors.New("node-memory-history")
	}
	return Observation{
		WindowStart: start, WindowEnd: end, Members: len(members),
		APIServerPeakRSSBytes: rss.maximum, MinimumNodeAvailableBytes: available.minimum,
		MaximumSampleGapSeconds: max(rss.maximumGap, available.maximumGap),
	}, nil
}

// Observe reads the original 24-hour window through the caller's approved transport.
// read receives ControlPlanePath or QueryPath with only the fixed metric query parameters.
func Observe(ctx context.Context, read func(context.Context, string) ([]byte, error)) (Observation, error) {
	return observe(ctx, read, windowStart, windowStart.Add(24*time.Hour))
}

// Complete checks the fixed window and the bounded measurements in a stored result.
func (o Observation) Complete() bool {
	return o.WindowStart.Equal(windowStart) && o.WindowEnd.Equal(windowStart.Add(24*time.Hour)) &&
		o.Members > 0 && o.MaximumSampleGapSeconds > 0 && o.MaximumSampleGapSeconds <= maximumGapSeconds &&
		o.APIServerPeakRSSBytes < 1<<53 && o.MinimumNodeAvailableBytes < 1<<53
}

type boundedOutput struct{ buffer bytes.Buffer }

func (b *boundedOutput) Write(p []byte) (int, error) {
	if len(p) > MaxResponseBytes-b.buffer.Len() {
		return 0, errEvidence
	}
	return b.buffer.Write(p)
}

// KubectlRead makes an authenticated, bounded read through the production API.
func KubectlRead(ctx context.Context, path string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "kubectl", "--context=admin@prod", "--request-timeout=30s", "get", "--raw", path)
	var output boundedOutput
	cmd.Stdout, cmd.Stderr = &output, io.Discard
	if err := cmd.Run(); err != nil {
		return nil, errEvidence
	}
	return output.buffer.Bytes(), nil
}
