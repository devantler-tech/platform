package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"time"
)

const (
	corootPrometheusHistoryQuery  = "up[2m]"
	corootPrometheusHistoryWindow = 2 * time.Minute
	corootPrometheusHistoryLimit  = 1 << 20
)

var (
	errCorootPrometheusHistory = errors.New("the Prometheus historical read returned no exact sample")
	corootPrometheusForward    = regexp.MustCompile(`^Forwarding from 127\.0\.0\.1:([1-9][0-9]{0,4}) -> 9090$`)
)

type corootPrometheusHistory struct {
	Time    int64
	Series  int
	Samples int
	Digest  string
}

type corootPrometheusSample struct {
	Millis int64
	Value  string
}

type corootPrometheusSeries struct {
	Labels  json.RawMessage
	Samples []corootPrometheusSample
}

func corootPrometheusPortForward(ctx context.Context, pod benchmarkResource) (*exec.Cmd, error) {
	if pod.Namespace != corootPrometheusNamespace || !kubeName.MatchString(pod.Name) || !isolationUID.MatchString(pod.UID) {
		return nil, errCorootPrometheusHistory
	}
	return prometheusPortForward(ctx, pod), nil
}

func prometheusPortForward(ctx context.Context, pod benchmarkResource) *exec.Cmd {
	return exec.CommandContext(ctx, "kubectl", "--context=admin@prod", "--request-timeout=12s",
		"--namespace="+pod.Namespace, "port-forward", "--address=127.0.0.1", "pod/"+pod.Name, ":9090")
}

func readCorootPrometheusHistory(ctx context.Context, pod benchmarkResource, at int64) (corootPrometheusHistory, error) {
	ctx, cancel := context.WithTimeout(ctx, 22*time.Second)
	defer cancel()
	cmd, err := corootPrometheusPortForward(ctx, pod)
	if err != nil {
		return corootPrometheusHistory{}, err
	}
	return readPrometheusForwardedHistory(ctx, cancel, cmd, at)
}

func readCorootPrometheusReplayHistory(ctx context.Context, run string, pod benchmarkResource, at int64) (corootPrometheusHistory, error) {
	ctx, cancel := context.WithTimeout(ctx, 22*time.Second)
	defer cancel()
	cmd, err := corootPrometheusReplayPortForward(ctx, run, pod)
	if err != nil {
		return corootPrometheusHistory{}, err
	}
	return readPrometheusForwardedHistory(ctx, cancel, cmd, at)
}

func corootPrometheusReplayPortForward(ctx context.Context, run string, pod benchmarkResource) (*exec.Cmd, error) {
	if !validCanonicalRunID(run) || !corootPrometheusArchivedPod.MatchString(pod.Name) ||
		!stageResourceMatches(pod, pod.Name, corootPrometheusReplayPrefix+run) {
		return nil, errCorootPrometheusHistory
	}
	return prometheusPortForward(ctx, pod), nil
}

func readPrometheusForwardedHistory(ctx context.Context, cancel context.CancelFunc, cmd *exec.Cmd, at int64) (corootPrometheusHistory, error) {
	var history corootPrometheusHistory
	err := withPrometheusForward(cancel, cmd, func(address string) error {
		var err error
		history, err = queryCorootPrometheusHistory(ctx, address, at)
		return err
	})
	return history, err
}

func withPrometheusForward(cancel context.CancelFunc, cmd *exec.Cmd, read func(string) error) error {
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return errCorootPrometheusHistory
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		return errCorootPrometheusHistory
	}
	defer func() {
		cancel()
		_ = cmd.Wait()
	}()
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 256), 4096)
	for scanner.Scan() {
		match := corootPrometheusForward.FindStringSubmatch(scanner.Text())
		if len(match) == 2 {
			return read("http://127.0.0.1:" + match[1])
		}
	}
	return errCorootPrometheusHistory
}

func queryCorootPrometheusHistory(ctx context.Context, address string, at int64) (corootPrometheusHistory, error) {
	var none corootPrometheusHistory
	if !validCorootPrometheusHistoryTime(at) {
		return none, errCorootPrometheusHistory
	}
	params := url.Values{
		"query":   {corootPrometheusHistoryQuery},
		"time":    {strconv.FormatInt(at, 10)},
		"timeout": {"5s"},
	}
	body, err := queryForwardedPrometheus(ctx, address, "/api/v1/query?"+params.Encode(), corootPrometheusHistoryLimit, 7*time.Second)
	if err != nil {
		return none, err
	}
	return parseCorootPrometheusHistory(body, at)
}

func queryForwardedPrometheus(ctx context.Context, address, query string, responseLimit int64, timeout time.Duration) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address+query, nil)
	if err != nil {
		return nil, errCorootPrometheusHistory
	}
	transport := &http.Transport{DisableCompression: true, DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, errCorootPrometheusHistory
	}
	body, readErr := io.ReadAll(io.LimitReader(response.Body, responseLimit+1))
	closeErr := response.Body.Close()
	if response.StatusCode != http.StatusOK || readErr != nil || closeErr != nil || int64(len(body)) > responseLimit {
		return nil, errCorootPrometheusHistory
	}
	return body, nil
}

func parseCorootPrometheusHistory(body []byte, at int64) (corootPrometheusHistory, error) {
	var none corootPrometheusHistory
	var result struct {
		Status   string
		Warnings []string
		Data     struct {
			ResultType string
			Result     []struct {
				Metric     map[string]string
				Values     [][]json.RawMessage
				Histograms []json.RawMessage
			}
		}
	}
	if !validCorootPrometheusHistoryTime(at) ||
		json.Unmarshal(body, &result) != nil || result.Status != "success" || result.Data.ResultType != "matrix" ||
		len(result.Warnings) != 0 || len(result.Data.Result) == 0 {
		return none, errCorootPrometheusHistory
	}

	endMillis := at * 1000
	startMillis := endMillis - corootPrometheusHistoryWindow.Milliseconds()
	matrix := make([]corootPrometheusSeries, 0, len(result.Data.Result))
	seenLabels := make(map[string]bool, len(result.Data.Result))
	sampleCount := 0
	for _, row := range result.Data.Result {
		if row.Metric["__name__"] != "up" || len(row.Values) == 0 || len(row.Histograms) != 0 {
			return none, errCorootPrometheusHistory
		}
		labels, err := json.Marshal(row.Metric)
		if err != nil || seenLabels[string(labels)] {
			return none, errCorootPrometheusHistory
		}
		seenLabels[string(labels)] = true
		series := corootPrometheusSeries{Labels: labels, Samples: make([]corootPrometheusSample, 0, len(row.Values))}
		// Prometheus 2.55 includes the sample at either boundary when present.
		previous := startMillis - 1
		for _, raw := range row.Values {
			sample, err := parseCorootPrometheusSample(raw, startMillis, endMillis)
			if err != nil || sample.Millis <= previous {
				return none, errCorootPrometheusHistory
			}
			series.Samples = append(series.Samples, sample)
			previous = sample.Millis
		}
		sampleCount += len(series.Samples)
		matrix = append(matrix, series)
	}
	sort.Slice(matrix, func(i, j int) bool { return string(matrix[i].Labels) < string(matrix[j].Labels) })
	encoded, err := json.Marshal(struct {
		Time   int64
		Matrix []corootPrometheusSeries
	}{at, matrix})
	if err != nil {
		return none, errCorootPrometheusHistory
	}
	return corootPrometheusHistory{
		Time: at, Series: len(matrix), Samples: sampleCount, Digest: fmt.Sprintf("%x", sha256.Sum256(encoded)),
	}, nil
}

func validCorootPrometheusHistoryTime(at int64) bool {
	return at > int64(corootPrometheusHistoryWindow/time.Second) && at < 1<<41
}

func parseCorootPrometheusSample(raw []json.RawMessage, start, end int64) (corootPrometheusSample, error) {
	var at float64
	var value string
	if len(raw) != 2 || json.Unmarshal(raw[0], &at) != nil || json.Unmarshal(raw[1], &value) != nil ||
		at < float64(start)/1000 || at > float64(end)/1000 || (value != "0" && value != "1") {
		return corootPrometheusSample{}, errCorootPrometheusHistory
	}
	millis := int64(math.Round(at * 1000))
	if float64(millis)/1000 != at {
		return corootPrometheusSample{}, errCorootPrometheusHistory
	}
	return corootPrometheusSample{Millis: millis, Value: value}, nil
}
