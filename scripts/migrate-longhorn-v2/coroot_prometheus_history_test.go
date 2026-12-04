package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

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
