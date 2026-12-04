package main

import (
	"strings"
	"testing"
)

func TestClickHouseQueueDiagnosticsReportOnlyBoundedTaskSignals(t *testing.T) {
	raw := []byte("{\"Kind\":\"GET_PART\",\"Pending\":\"3\",\"Executing\":\"1\",\"Failed\":\"2\",\"Tries\":4,\"Postponed\":6,\"OldestUnix\":100,\"ObservedUnix\":160,\"ErrorCodes\":[999],\"PostponeReasons\":[\"NONE\",\"PART_DEPENDENCY\",\"RETRY_BACKOFF\"]}\n")
	result, err := formatCorootClickHouseQueue(raw)
	want := "GET_PART pending=3 executing=1 failed=2 tries=4 postponed=6 oldestSeconds=60 codes=[999] postponeReasons=[PART_DEPENDENCY RETRY_BACKOFF]"
	if err != nil || result != want {
		t.Fatalf("unexpected queue diagnostic %q, %v", result, err)
	}
	result, err = formatCorootClickHouseQueue(nil)
	if err != nil || result != "no pending tasks at follow-up" {
		t.Fatalf("unexpected empty follow-up %q, %v", result, err)
	}
}

func TestClickHouseQueueDiagnosticsRejectUnknownAndInconsistentRows(t *testing.T) {
	valid := "{\"Kind\":\"GET_PART\",\"Pending\":\"3\",\"Executing\":\"1\",\"Failed\":\"2\",\"Tries\":4,\"Postponed\":6,\"OldestUnix\":100,\"ObservedUnix\":160,\"ErrorCodes\":[999],\"PostponeReasons\":[\"NONE\",\"PART_DEPENDENCY\"]}\n"
	for name, payload := range map[string]string{
		"unknown kind":    strings.Replace(valid, "GET_PART", "a private value", 1),
		"unexpected data": strings.Replace(valid, "\"Tries\":4", "\"Part\":\"a private value\"", 1),
		"future work":     strings.Replace(valid, "\"OldestUnix\":100", "\"OldestUnix\":170", 1),
		"invalid count":   strings.Replace(valid, "\"Pending\":\"3\"", "\"Pending\":\"0\"", 1),
		"missing count":   strings.Replace(valid, "\"Executing\":\"1\",", "", 1),
		"duplicate kind":  valid + valid,
		"unknown reason":  strings.Replace(valid, "PART_DEPENDENCY", "a private value", 1),
		"repeated reason": strings.Replace(valid, "PART_DEPENDENCY", "NONE", 1),
		"empty reasons":   strings.Replace(valid, "\"NONE\",\"PART_DEPENDENCY\"", "", 1),
	} {
		t.Run(name, func(t *testing.T) {
			got, err := formatCorootClickHouseQueue([]byte(payload))
			if err == nil || got != "" {
				t.Fatalf("malformed queue diagnostic was accepted")
			}
		})
	}
}
