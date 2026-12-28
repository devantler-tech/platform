package agentmetrics

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/iotest"
)

func TestFilterQueryResponseProjectsApprovedFields(t *testing.T) {
	for _, test := range []struct {
		name string
		body string
		want string
	}{
		{
			name: "instant vector",
			body: `{
				"status":"success", "infos":["example text"],
				"data":{"resultType":"vector","result":[{
					"metric":{"__name__":"test_cpu_seconds_total","namespace":"monitoring",
						"pod":"example-pod","message":"example text"},
					"value":[42.5,"3e-4"],"note":"example text"
				}]}
			}`,
			want: `{
				"status":"success","data":{"resultType":"vector","result":[{
					"metric":{"__name__":"test_cpu_seconds_total","namespace":"monitoring"},
					"value":[42.5,"3e-4"]
				}]}
			}`,
		},
		{
			name: "range vector with omitted labels",
			body: `{
				"status":"success","infos":["example text"],
				"data":{"resultType":"matrix","result":[{
					"metric":{"job":"example-job"},"values":[[42,"NaN"],[43,"+Inf"],[44,"-Inf"]]
				}]}
			}`,
			want: `{
				"status":"success","data":{"resultType":"matrix","result":[{
					"metric":{},"values":[[42,"NaN"],[43,"+Inf"],[44,"-Inf"]]
				}]}
			}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var want bytes.Buffer
			if err := json.Compact(&want, []byte(test.want)); err != nil {
				t.Fatal(err)
			}
			got, err := FilterQueryResponse(strings.NewReader(test.body), "monitoring", []string{"test_cpu_seconds_total"})
			if err != nil || !bytes.Equal(got, want.Bytes()) {
				t.Fatalf("got %s, %v; want %s", got, err, want.String())
			}
		})
	}
}

func TestFilterQueryResponseRejectsUnusableResults(t *testing.T) {
	queryReply := func(kind, entries string) string {
		return fmt.Sprintf(`{"status":"success","data":{"resultType":%q,"result":[%s]}}`, kind, entries)
	}
	vector := func(entries string) string { return queryReply("vector", entries) }
	matrix := func(entries string) string { return queryReply("matrix", entries) }
	entry := `{"metric":{"namespace":"monitoring"},"value":[42,"1"]}`
	for _, test := range []struct {
		name string
		body string
		want error
	}{
		{"wrong namespace", vector(`{"metric":{"namespace":"other"},"value":[42,"1"]}`), errResponse},
		{"blank namespace", vector(`{"metric":{"namespace":""},"value":[42,"1"]}`), errResponse},
		{"wrong metric", vector(`{"metric":{"__name__":"test_log_lines"},"value":[42,"1"]}`), errResponse},
		{"text sample", vector(`{"value":[42,"example text"]}`), errResponse},
		{"extra sample field", vector(`{"value":[42,"1","example text"]}`), errResponse},
		{"null timestamp", vector(`{"value":[null,"1"]}`), errResponse},
		{"wrong value representation", vector(`{"value":[42,1]}`), errResponse},
		{"matrix samples in a vector", vector(`{"value":[42,"1"],"values":[[42,"2"]]}`), errResponse},
		{"native histogram", vector(`{"histogram":[42,{}]}`), errResponse},
		{"mixed histogram", matrix(`{"values":[[42,"1"]],"histograms":[[43,{}]]}`), errResponse},
		{"empty samples", matrix(`{"values":[]}`), errResponse},
		{"projected duplicate", vector(entry + `,{"metric":{"namespace":"monitoring","pod":"other-pod"},"value":[42,"2"]}`), errResponse},
		{"too many series", vector(entry + strings.Repeat(","+entry, maxSeries)), errResponse},
		{"too many bytes", vector(entry) + strings.Repeat(" ", maxResponseBytes), errResponse},
		{"upstream error", `{"status":"error","error":"example text"}`, errResponse},
		{"partial result", strings.Replace(vector(entry), `"status":"success"`, `"status":"success","isPartial":true`, 1), errResponse},
		{"upstream warning", strings.Replace(vector(entry), `"status":"success"`, `"status":"success","warnings":["example text"]`, 1), errResponse},
		{"unsupported result", queryReply("string", `42,"example text"`), errResponse},
		{"trailing object", vector(entry) + `{}`, errResponse},
		{"empty result", vector(""), ErrNoData},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := FilterQueryResponse(strings.NewReader(test.body), "monitoring", []string{"test_cpu_seconds_total"})
			if got != nil || !errors.Is(err, test.want) {
				t.Fatalf("got %s, %v; want no response and %v", got, err, test.want)
			}
		})
	}
}

func TestFilterQueryResponseHidesUpstreamReadError(t *testing.T) {
	source := iotest.ErrReader(errors.New("example private detail"))
	got, err := FilterQueryResponse(source, "monitoring", []string{"test_cpu_seconds_total"})
	if got != nil || !errors.Is(err, errResponse) || strings.Contains(err.Error(), "example private detail") {
		t.Fatalf("got %s, %v; want only a generic error", got, err)
	}
}
