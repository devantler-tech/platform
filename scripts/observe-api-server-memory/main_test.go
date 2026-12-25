package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	idA = "00000000000000000000000000000001"
	idB = "00000000000000000000000000000002"
	idC = "00000000000000000000000000000003"
)

var fixtureStart = time.Date(2026, 12, 2, 0, 1, 13, 0, time.UTC)

func sampleSeries(machine, metric, container string, values ...string) map[string]any {
	labels := map[string]string{"machine_id": machine, "__name__": metric}
	if container != "" {
		labels["container_id"] = container
	}
	samples := make([][]any, len(values))
	for i, value := range values {
		samples[i] = []any{fixtureStart.Add(time.Duration(i+1) * 30 * time.Second).Unix(), value}
	}
	return map[string]any{"metric": labels, "values": samples}
}

func matrix(series ...map[string]any) []byte {
	out, _ := json.Marshal(map[string]any{
		"status": "success", "data": map[string]any{"resultType": "matrix", "result": series},
	})
	return out
}

func TestObserveUsesFixedReadScopeAndReportsBothExtrema(t *testing.T) {
	const memberA = "/k8s/kube-system/kube-apiserver-test-a/kube-apiserver"
	const memberB = "/k8s/kube-system/kube-apiserver-test-b/kube-apiserver"
	source := []byte("{\"apiVersion\":\"v1\",\"kind\":\"NodeList\",\"items\":[" +
		"{\"metadata\":{\"name\":\"test-b\"},\"status\":{\"nodeInfo\":{\"machineID\":\"" + idB + "\"}}}," +
		"{\"metadata\":{\"name\":\"test-a\"},\"status\":{\"nodeInfo\":{\"machineID\":\"" + idA + "\"}}}]}")
	rss := matrix(sampleSeries(idA, apiServerMetric, memberA, "14", "11", "13"),
		sampleSeries(idB, apiServerMetric, memberB, "19", "12", "17"))
	available := matrix(sampleSeries(idA, availableMetric, "", "200", "100", "300"),
		sampleSeries(idB, availableMetric, "", "75", "88", "90"))
	end := fixtureStart.Add(90 * time.Second)
	var paths []string
	read := func(_ context.Context, path string) ([]byte, error) {
		paths = append(paths, path)
		if path == controlPlanePath {
			return source, nil
		}
		u, err := url.Parse(path)
		if err != nil || u.Path != prometheusPath || u.Query().Get("time") != strconv.FormatInt(end.Unix(), 10) {
			t.Fatalf("unexpected fixed Prometheus request %q, want query at %d", path, end.Unix())
		}
		switch u.Query().Get("query") {
		case apiServerMetric + "{container_id=~\"/k8s/kube-system/kube-apiserver-[^/]+/kube-apiserver\"}[90s]":
			return rss, nil
		case availableMetric + "{machine_id=~\"" + idA + "|" + idB + "\"}[90s]":
			return available, nil
		default:
			return nil, errors.New("unexpected query")
		}
	}
	got, err := observe(t.Context(), read, fixtureStart, end)
	if err != nil {
		t.Fatal(err)
	}
	if got.WindowStart != fixtureStart || got.WindowEnd != end || got.Members != 2 ||
		got.APIServerPeakRSSBytes != 19 || got.MinimumNodeAvailableBytes != 75 ||
		got.MaximumSampleGapSeconds != 30 || len(paths) != 3 || paths[0] != controlPlanePath {
		t.Fatalf("unexpected result %+v through %v", got, paths)
	}
	printed, err := json.Marshal(got)
	if err != nil || strings.Contains(string(printed), idA) || strings.Contains(string(printed), "test-a") {
		t.Fatal("the report exposed a member identity")
	}
}

func TestIncompleteHistoricalEvidenceFailsClosed(t *testing.T) {
	const memberA = "/k8s/kube-system/kube-apiserver-test-a/kube-apiserver"
	const memberB = "/k8s/kube-system/kube-apiserver-test-b/kube-apiserver"
	start, end := fixtureStart, fixtureStart.Add(90*time.Second)
	expected := map[string]string{idA: memberA, idB: memberB}
	a := sampleSeries(idA, apiServerMetric, memberA, "1", "3", "2")
	b := sampleSeries(idB, apiServerMetric, memberB, "8", "6", "5")
	missingEdges := sampleSeries(idB, apiServerMetric, memberB, "8")
	missingEdges["values"] = [][]any{{start.Unix() + 29, "8"}}
	gap := sampleSeries(idB, apiServerMetric, memberB, "8", "6", "5")
	gap["values"] = [][]any{{start.Unix() + 1, "8"}, {end.Unix(), "5"}}
	unordered := sampleSeries(idB, apiServerMetric, memberB, "8", "6", "5")
	slices.Reverse(unordered["values"].([][]any))
	warnings := strings.Replace(string(matrix(a, b)), "\"status\":\"success\"", "\"status\":\"success\",\"warnings\":[\"partial\"]", 1)
	fixtures := map[string][]byte{
		"missing member":      matrix(a),
		"missing window end":  matrix(a, missingEdges),
		"internal gap":        matrix(a, gap),
		"duplicate member":    matrix(a, a),
		"unexpected member":   matrix(a, sampleSeries(idC, apiServerMetric, memberB, "8", "6", "5")),
		"mismatched exporter": matrix(a, sampleSeries(idB, availableMetric, memberB, "8", "6", "5")),
		"mismatched pod":      matrix(a, sampleSeries(idB, apiServerMetric, memberA, "8", "6", "5")),
		"nonfinite bytes":     matrix(a, sampleSeries(idB, apiServerMetric, memberB, "8", "NaN", "5")),
		"unordered samples":   matrix(a, unordered),
		"query warnings":      []byte(warnings),
		"non-JSON":            []byte("<html>sign in</html>"),
	}
	for name, payload := range fixtures {
		t.Run(name, func(t *testing.T) {
			if _, err := summarize(payload, apiServerMetric, expected, start, end); err == nil {
				t.Fatal("incomplete or invalid evidence was accepted")
			}
		})
	}
}

func TestObserveRefusesUnknownNodeIdentityBeforeQuery(t *testing.T) {
	var paths []string
	read := func(_ context.Context, path string) ([]byte, error) {
		paths = append(paths, path)
		return []byte("{\"apiVersion\":\"v1\",\"kind\":\"NodeList\",\"items\":[{\"metadata\":{\"name\":\"test-a\"},\"status\":{\"nodeInfo\":{\"machineID\":\"invalid\"}}}]}"), nil
	}
	if _, err := observe(t.Context(), read, fixtureStart, fixtureStart.Add(time.Hour)); err == nil ||
		!slices.Equal(paths, []string{controlPlanePath}) {
		t.Fatalf("malformed node identity was not refused at the inventory boundary: paths=%v err=%v", paths, err)
	}
}

func TestAllowedEnvironmentRequiresFixedProtectedDispatch(t *testing.T) {
	values := map[string]string{
		"GITHUB_REPOSITORY":  "devantler-tech/platform",
		"GITHUB_EVENT_NAME":  "workflow_dispatch",
		"GITHUB_REF":         "refs/heads/main",
		"GITHUB_RUN_ATTEMPT": "1",
		"GITHUB_SHA":         strings.Repeat("a", 40),
		"PROD_OPERATION":     "observe-api-server-memory",
	}
	read := func(key string) string { return values[key] }
	if !allowedEnvironment(read) {
		t.Fatal("the protected dispatch was rejected")
	}
	for key, original := range values {
		values[key] = "wrong"
		if allowedEnvironment(read) {
			t.Errorf("%s was not enforced", key)
		}
		values[key] = original
	}
}
