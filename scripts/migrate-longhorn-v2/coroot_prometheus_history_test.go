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
	for _, trial := range []struct {
		name, response string
		valid          bool
	}{
		{name: "one nonempty historical result", response: fmt.Sprintf(`{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[%d,"11"]}]}}`, at), valid: true},
		{name: "missing samples", response: `{"status":"success","data":{"resultType":"vector","result":[]}}`},
		{name: "stale sample", response: fmt.Sprintf(`{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[%d,"11"]}]}}`, at-1)},
		{name: "zero samples", response: fmt.Sprintf(`{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[%d,"0"]}]}}`, at)},
		{name: "partial query warning", response: fmt.Sprintf(`{"status":"success","warnings":["incomplete"],"data":{"resultType":"vector","result":[{"metric":{},"value":[%d,"11"]}]}}`, at)},
	} {
		t.Run(trial.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/v1/query" || r.URL.Query().Get("query") != corootPrometheusHistoryQuery ||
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
			if err == nil && (history.Time != at || history.Series != 11) {
				t.Fatal("the read validated a different historical witness")
			}
		})
	}
}
