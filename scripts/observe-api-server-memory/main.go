// Command observe-api-server-memory reads the fixed post-rollout window for Platform issue #6931.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	operation              = "observe-api-server-memory"
	controlPlanePath       = "/api/v1/nodes?labelSelector=node-role.kubernetes.io%2Fcontrol-plane"
	prometheusPath         = "/api/v1/namespaces/observability/services/coroot-prometheus:9090/proxy/api/v1/query"
	apiServerMetric        = "container_resources_memory_rss_bytes"
	availableMetric        = "node_resources_memory_available_bytes"
	maximumGapSeconds      = 60
	maximumResponseBytes   = 8 * 1024 * 1024
	apiServerContainerPath = "/k8s/kube-system/kube-apiserver-"
)

var (
	machinePattern = regexp.MustCompile("^[0-9a-f]{32}$")
	commitPattern  = regexp.MustCompile("^[0-9a-f]{40}$")
	windowStart    = time.Date(2026, 12, 2, 0, 1, 13, 0, time.UTC)
	errEvidence    = errors.New("incomplete or invalid evidence")
)

type readAPI func(context.Context, string) ([]byte, error)

type observation struct {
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
	data, err := read(ctx, prometheusPath+"?"+params.Encode())
	if err != nil {
		return metricSummary{}, errEvidence
	}
	return summarize(data, metric, members, start, end)
}

func observe(ctx context.Context, read readAPI, start, end time.Time) (observation, error) {
	data, err := read(ctx, controlPlanePath)
	if err != nil {
		return observation{}, errors.New("control-plane-inventory")
	}
	members, err := controlPlaneMembers(data)
	if err != nil {
		return observation{}, errors.New("control-plane-inventory")
	}

	rss, err := readMetric(ctx, read, apiServerMetric,
		"{container_id=~\""+apiServerContainerPath+"[^/]+/kube-apiserver\"}", members, start, end)
	if err != nil {
		return observation{}, errors.New("api-server-memory-history")
	}
	ids := make([]string, 0, len(members))
	for id := range members {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	available, err := readMetric(ctx, read, availableMetric,
		"{machine_id=~\""+strings.Join(ids, "|")+"\"}", members, start, end)
	if err != nil {
		return observation{}, errors.New("node-memory-history")
	}
	return observation{
		WindowStart: start, WindowEnd: end, Members: len(members),
		APIServerPeakRSSBytes: rss.maximum, MinimumNodeAvailableBytes: available.minimum,
		MaximumSampleGapSeconds: max(rss.maximumGap, available.maximumGap),
	}, nil
}

func allowedEnvironment(get func(string) string) bool {
	return get("GITHUB_REPOSITORY") == "devantler-tech/platform" && get("GITHUB_EVENT_NAME") == "workflow_dispatch" &&
		get("GITHUB_REF") == "refs/heads/main" && get("GITHUB_RUN_ATTEMPT") == "1" &&
		get("PROD_OPERATION") == operation && commitPattern.MatchString(get("GITHUB_SHA"))
}

type boundedOutput struct{ buffer bytes.Buffer }

func (b *boundedOutput) Write(p []byte) (int, error) {
	if len(p) > maximumResponseBytes-b.buffer.Len() {
		return 0, errEvidence
	}
	return b.buffer.Write(p)
}

func kubectlRead(ctx context.Context, path string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "kubectl", "--context=admin@prod", "--request-timeout=30s", "get", "--raw", path)
	var output boundedOutput
	cmd.Stdout, cmd.Stderr = &output, io.Discard
	if err := cmd.Run(); err != nil {
		return nil, errEvidence
	}
	return output.buffer.Bytes(), nil
}

func main() {
	if len(os.Args) != 1 || !allowedEnvironment(os.Getenv) {
		fmt.Println("API_SERVER_MEMORY=UNVERIFIED stage=dispatch")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	report, err := observe(ctx, kubectlRead, windowStart, windowStart.Add(24*time.Hour))
	if err != nil {
		fmt.Printf("API_SERVER_MEMORY=UNVERIFIED stage=%s\n", err)
		os.Exit(2)
	}
	report.SourceSHA = os.Getenv("GITHUB_SHA")
	if err := json.NewEncoder(os.Stdout).Encode(report); err != nil {
		os.Exit(2)
	}
}
