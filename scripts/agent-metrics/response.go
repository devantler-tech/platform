package agentmetrics

import (
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strconv"
)

const (
	maxResponseBytes = 256 * 1024
	maxSeries        = 100
)

// ErrNoData tells callers to report an unknown observation.
var ErrNoData = errors.New("metrics response has no series")

var errResponse = errors.New("metrics response is unavailable")

type response struct {
	Status    string            `json:"status"`
	IsPartial bool              `json:"isPartial,omitempty"`
	Warnings  []json.RawMessage `json:"warnings,omitempty"`
	Data      struct {
		ResultType string   `json:"resultType"`
		Result     []series `json:"result"`
	} `json:"data"`
}

type series struct {
	Metric     map[string]string `json:"metric"`
	Value      sample            `json:"value,omitempty"`
	Values     []sample          `json:"values,omitempty"`
	Histogram  json.RawMessage   `json:"histogram,omitempty"`
	Histograms json.RawMessage   `json:"histograms,omitempty"`
}

type sample []json.RawMessage

// FilterQueryResponse projects a successful vector or matrix to approved labels
// and numeric samples. Pass the namespace and metric allowlist used to authorize
// the query. Aggregations may omit those labels, so authorize every selector
// before querying the store.
func FilterQueryResponse(source io.Reader, namespace string, metricNames []string) ([]byte, error) {
	if namespace == "" || len(metricNames) == 0 {
		return nil, errResponse
	}

	body, err := io.ReadAll(io.LimitReader(source, maxResponseBytes+1))
	if err != nil || len(body) > maxResponseBytes {
		return nil, errResponse
	}

	var reply response
	if err := json.Unmarshal(body, &reply); err != nil || reply.Status != "success" || reply.IsPartial || len(reply.Warnings) != 0 {
		return nil, errResponse
	}

	kind := reply.Data.ResultType
	if (kind != "vector" && kind != "matrix") || len(reply.Data.Result) > maxSeries {
		return nil, errResponse
	}
	if len(reply.Data.Result) == 0 {
		return nil, ErrNoData
	}

	seen := make(map[[2]string]struct{}, len(reply.Data.Result))
	for i := range reply.Data.Result {
		entry := &reply.Data.Result[i]
		if !entry.validSamples(kind) || !entry.keepLabels(namespace, metricNames) {
			return nil, errResponse
		}
		// Removing labels may make two originally distinct series indistinguishable.
		identity := [2]string{entry.Metric["__name__"], entry.Metric["namespace"]}
		if _, duplicate := seen[identity]; duplicate {
			return nil, errResponse
		}
		seen[identity] = struct{}{}
	}

	filtered, err := json.Marshal(reply)
	if err != nil || len(filtered) > maxResponseBytes {
		return nil, errResponse
	}
	return filtered, nil
}

func (entry *series) keepLabels(namespace string, metricNames []string) bool {
	labels := make(map[string]string, 2)
	if name, present := entry.Metric["__name__"]; present {
		if name == "" || !slices.Contains(metricNames, name) {
			return false
		}
		labels["__name__"] = name
	}
	if actual, present := entry.Metric["namespace"]; present {
		if actual != namespace {
			return false
		}
		labels["namespace"] = actual
	}
	entry.Metric = labels
	return true
}

func (entry series) validSamples(kind string) bool {
	if entry.Histogram != nil || entry.Histograms != nil {
		return false
	}
	if kind == "vector" {
		return entry.Values == nil && entry.Value.valid()
	}
	if entry.Value != nil || len(entry.Values) == 0 {
		return false
	}
	for _, value := range entry.Values {
		if !value.valid() {
			return false
		}
	}
	return true
}

func (value sample) valid() bool {
	if len(value) != 2 {
		return false
	}
	var timestamp *float64
	if err := json.Unmarshal(value[0], &timestamp); err != nil || timestamp == nil {
		return false
	}
	var text string
	if err := json.Unmarshal(value[1], &text); err != nil {
		return false
	}
	_, err := strconv.ParseFloat(text, 64)
	return err == nil
}
