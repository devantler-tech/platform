package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"strconv"
	"time"
)

const corootPrometheusHistoryQuery = "count(count_over_time(up[2m]))"

var (
	errCorootPrometheusHistory = errors.New("the Prometheus historical read returned no exact sample")
	corootPrometheusForward    = regexp.MustCompile(`^Forwarding from 127\.0\.0\.1:([1-9][0-9]{0,4}) -> 9090$`)
)

type corootPrometheusHistory struct {
	Time   int64
	Series uint64
}

func corootPrometheusPortForward(ctx context.Context, pod benchmarkResource) (*exec.Cmd, error) {
	if pod.Namespace != corootPrometheusNamespace || !kubeName.MatchString(pod.Name) || !isolationUID.MatchString(pod.UID) {
		return nil, errCorootPrometheusHistory
	}
	return exec.CommandContext(ctx, "kubectl", "--context=admin@prod", "--request-timeout=12s",
		"--namespace="+pod.Namespace, "port-forward", "--address=127.0.0.1", "pod/"+pod.Name, ":9090"), nil
}

func readCorootPrometheusHistory(ctx context.Context, pod benchmarkResource, at int64) (corootPrometheusHistory, error) {
	ctx, cancel := context.WithTimeout(ctx, 22*time.Second)
	cmd, err := corootPrometheusPortForward(ctx, pod)
	if err != nil {
		cancel()
		return corootPrometheusHistory{}, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return corootPrometheusHistory{}, errCorootPrometheusHistory
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		cancel()
		return corootPrometheusHistory{}, errCorootPrometheusHistory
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
			return queryCorootPrometheusHistory(ctx, "http://127.0.0.1:"+match[1], at)
		}
	}
	return corootPrometheusHistory{}, errCorootPrometheusHistory
}

func queryCorootPrometheusHistory(ctx context.Context, address string, at int64) (corootPrometheusHistory, error) {
	var none corootPrometheusHistory
	if at <= 0 {
		return none, errCorootPrometheusHistory
	}
	params := url.Values{
		"query":   {corootPrometheusHistoryQuery},
		"time":    {strconv.FormatInt(at, 10)},
		"timeout": {"5s"},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address+"/api/v1/query?"+params.Encode(), nil)
	if err != nil {
		return none, errCorootPrometheusHistory
	}
	transport := &http.Transport{DisableCompression: true, DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 7 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	response, err := client.Do(request)
	if err != nil {
		return none, errCorootPrometheusHistory
	}
	body, readErr := io.ReadAll(io.LimitReader(response.Body, 8193))
	closeErr := response.Body.Close()
	if response.StatusCode != http.StatusOK || readErr != nil || closeErr != nil || len(body) > 8192 {
		return none, errCorootPrometheusHistory
	}
	return parseCorootPrometheusHistory(body, at)
}

func parseCorootPrometheusHistory(body []byte, at int64) (corootPrometheusHistory, error) {
	var result struct {
		Status   string
		Warnings []string
		Data     struct {
			ResultType string
			Result     []struct {
				Metric map[string]string
				Value  []any
			}
		}
	}
	if json.Unmarshal(body, &result) != nil || result.Status != "success" || result.Data.ResultType != "vector" ||
		len(result.Warnings) != 0 || len(result.Data.Result) != 1 {
		return corootPrometheusHistory{}, errCorootPrometheusHistory
	}
	sample := result.Data.Result[0]
	if sample.Metric == nil || len(sample.Metric) != 0 || len(sample.Value) != 2 || sample.Value[0] != float64(at) {
		return corootPrometheusHistory{}, errCorootPrometheusHistory
	}
	raw, _ := sample.Value[1].(string)
	series, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || series == 0 || strconv.FormatUint(series, 10) != raw {
		return corootPrometheusHistory{}, errCorootPrometheusHistory
	}
	return corootPrometheusHistory{Time: at, Series: series}, nil
}
