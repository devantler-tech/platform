package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestCorootPrometheusHistoryTargetsTheVerifiedPod(t *testing.T) {
	pod := benchmarkResource{
		Name: "coroot-prometheus-79596644c9-hvcqr", Namespace: corootPrometheusNamespace,
		UID: "4ee1fb7e-9981-44b7-8e11-8cb77f2ae852",
	}
	cmd, err := corootPrometheusPortForward(t.Context(), pod)
	want := []string{"kubectl", "--context=admin@prod", "--request-timeout=12s",
		"--namespace=observability", "port-forward", "--address=127.0.0.1",
		"pod/coroot-prometheus-79596644c9-hvcqr", ":9090"}
	if err != nil || !slices.Equal(cmd.Args, want) {
		t.Fatalf("the historical query is not bound to the exact verified Pod: %v", err)
	}
	for _, invalid := range []benchmarkResource{
		{Name: "coroot-prometheus", Namespace: corootPrometheusNamespace},
		{Name: "service/coroot-prometheus", Namespace: pod.Namespace, UID: pod.UID},
		{Name: pod.Name, Namespace: "default", UID: pod.UID},
	} {
		if cmd, err := corootPrometheusPortForward(t.Context(), invalid); err == nil || cmd != nil {
			t.Fatal("an unbound historical query acquired a port-forward")
		}
	}
}

func TestCorootPrometheusHistoryBindsTheExactEvaluationTime(t *testing.T) {
	const at = int64(1796345000)
	const matrix = `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"__name__":"up"},"values":%s}]}}`
	for _, trial := range []struct {
		name, response string
		valid          bool
	}{
		{name: "both native window boundaries", response: fmt.Sprintf(matrix, `[[1796344880,"1"],[1796345000,"0"]]`), valid: true},
		{name: "missing samples", response: fmt.Sprintf(matrix, `[]`)},
		{name: "stale sample", response: fmt.Sprintf(matrix, `[[1796344879.999,"1"]]`)},
		{name: "future sample", response: fmt.Sprintf(matrix, `[[1796345000.001,"1"]]`)},
		{name: "sub-millisecond sample", response: fmt.Sprintf(matrix, `[[1796344990.1251,"1"]]`)},
		{name: "duplicate timestamps", response: fmt.Sprintf(matrix, `[[1796344990,"0"],[1796344990,"1"]]`)},
		{name: "out of order", response: fmt.Sprintf(matrix, `[[1796345000,"0"],[1796344990,"1"]]`)},
		{name: "invalid up value", response: fmt.Sprintf(matrix, `[[1796344990,"3"]]`)},
		{name: "numeric up value", response: fmt.Sprintf(matrix, `[[1796344990,1]]`)},
		{name: "invalid tuple", response: fmt.Sprintf(matrix, `[[1796344990,"1",0]]`)},
		{name: "trailing JSON", response: fmt.Sprintf(matrix, `[[1796344990,"1"]]`) + `{}`},
		{name: "partial query warning", response: `{"status":"success","warnings":["incomplete"],"data":{"resultType":"matrix","result":[{"metric":{"__name__":"up"},"values":[[1796345000,"1"]]}]}}`},
	} {
		t.Run(trial.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/v1/query" || r.URL.Query().Get("query") != "up[2m]" ||
					r.URL.Query().Get("time") != "1796345000" || r.URL.Query().Get("timeout") != "5s" {
					http.Error(w, "unexpected scoped read", http.StatusBadRequest)
					return
				}
				_, _ = fmt.Fprint(w, trial.response)
			}))
			defer server.Close()
			history, err := queryCorootPrometheusHistory(t.Context(), server.URL, at)
			if (err == nil) != trial.valid {
				t.Fatalf("unexpected result: %v", err)
			}
			if err == nil && (history.Time != at || history.Series != 1 || history.Samples != 2 || len(history.Digest) != 64) {
				t.Fatal("the read validated a different historical witness")
			}
		})
	}
}

func TestCorootPrometheusHistoryRejectsTheSameSeriesCountWithDifferentSamples(t *testing.T) {
	const at = int64(1796345000)
	const prefix = `{"status":"success","data":{"resultType":"matrix","result":[`
	const suffix = `]}}`
	const prometheus = `{"metric":{"__name__":"up","job":"prometheus"},"values":[[1796344990.125,"1"],[1796345000,"0"]]}`
	const coroot = `{"metric":{"__name__":"up","job":"coroot"},"values":[[1796344995,"1"]]}`
	read := func(matrix string) corootPrometheusHistory {
		t.Helper()
		history, err := parseCorootPrometheusHistory([]byte(prefix+matrix+suffix), at)
		if err != nil {
			t.Fatalf("read native historical sample matrix: %v", err)
		}
		return history
	}
	before := read(prometheus + "," + coroot)
	if equivalent := read(coroot + "," + `{"metric":{"job":"prometheus","__name__":"up"},"values":[[1796344990.125,"1"],[1796345000,"0"]]}`); equivalent != before {
		t.Fatal("series or label order changed the historical witness")
	}
	if _, err := parseCorootPrometheusHistory([]byte(prefix+prometheus+","+prometheus+suffix), at); err == nil {
		t.Fatal("duplicate series was accepted")
	}
	for _, changed := range []string{
		`{"metric":{"__name__":"up","job":"prometheus"},"values":[[1796344990.125,"0"],[1796345000,"0"]]}`,
		`{"metric":{"__name__":"up","job":"prometheus"},"values":[[1796344990.126,"1"],[1796345000,"0"]]}`,
		`{"metric":{"__name__":"up","job":"prometheus"},"values":[[1796345000,"0"]]}`,
		`{"metric":{"__name__":"up","job":"different"},"values":[[1796344990.125,"1"],[1796345000,"0"]]}`,
	} {
		if after := read(changed + "," + coroot); before == after {
			t.Fatal("changed samples or labels retained the same historical witness")
		}
	}
}
