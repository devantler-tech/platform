package main

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devantler-tech/platform/internal/apiservermemory"
)

func TestCorootPrometheusMemoryWindowUsesOnlyTheOwnedReplayPod(t *testing.T) {
	record := prometheusReplayRecordFixture()
	cmd, err := corootPrometheusReplayPortForward(t.Context(), record.Run, record.Recovered.Pod)
	if err != nil {
		t.Fatal(err)
	}
	expected := []string{"kubectl", "--context=admin@prod", "--request-timeout=12s",
		"--namespace=" + record.Recovered.Pod.Namespace, "port-forward", "--address=127.0.0.1",
		"pod/" + record.Recovered.Pod.Name, ":9090"}
	if !slices.Equal(cmd.Args, expected) {
		t.Fatal("the reader did not bind the restore pod and loopback")
	}
	for _, invalid := range []benchmarkResource{
		record.Original.Pod,
		{Name: record.Recovered.Pod.Name, Namespace: corootPrometheusReplayPrefix + "49001020308", UID: record.Recovered.Pod.UID},
		{Name: record.Recovered.Pod.Name, Namespace: record.Recovered.Pod.Namespace, UID: "unknown"},
	} {
		if _, err := corootPrometheusReplayPortForward(t.Context(), record.Run, invalid); err == nil {
			t.Fatal("a pod outside the owned replay was accepted")
		}
	}
}

func TestAuthorizeCorootPrometheusMemoryWindow(t *testing.T) {
	digest := strings.Repeat("a", 64)
	regular := corootPrometheusReplayOperation + ":" + digest
	guarded := map[string]string{
		"GITHUB_ACTIONS": "true", "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REF": "refs/heads/main",
		"GITHUB_REPOSITORY": "devantler-tech/platform", "GITHUB_RUN_ATTEMPT": "1", "RUNNER_ENVIRONMENT": "github-hosted",
		"GITHUB_WORKFLOW_REF": "devantler-tech/platform/.github/workflows/prepare-longhorn-v2-node.yaml@refs/heads/main",
		"GITHUB_SHA":          strings.Repeat("c", 40), "GITHUB_RUN_ID": "72003",
		"LONGHORN_V2_OPERATION": corootPrometheusReplayOperation,
	}
	for _, tt := range []struct {
		name, confirmation, ref, attempt, target string
		allowed                                  bool
	}{
		{name: "standard replay", confirmation: regular, allowed: true},
		{name: "fixed window", confirmation: regular + corootPrometheusMemoryWindowSuffix, allowed: true},
		{name: "any other window", confirmation: regular + ":2026-12-01"},
		{name: "unbound snapshot", confirmation: corootPrometheusReplayOperation + corootPrometheusMemoryWindowSuffix},
		{name: "extra suffix", confirmation: regular + corootPrometheusMemoryWindowSuffix + ":extra"},
		{name: "topic branch", confirmation: regular + corootPrometheusMemoryWindowSuffix, ref: "refs/heads/topic"},
		{name: "retry", confirmation: regular + corootPrometheusMemoryWindowSuffix, attempt: "2"},
		{name: "scoped node input", confirmation: regular + corootPrometheusMemoryWindowSuffix, target: "prod-worker-1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := func(key string) string {
				switch {
				case key == "LONGHORN_V2_CONFIRM":
					return tt.confirmation
				case key == "GITHUB_REF" && tt.ref != "":
					return tt.ref
				case key == "GITHUB_RUN_ATTEMPT" && tt.attempt != "":
					return tt.attempt
				case key == "LONGHORN_V2_NODE":
					return tt.target
				default:
					return guarded[key]
				}
			}
			got, err := authorizeCorootPrometheusReplay(env)
			if (err == nil) != tt.allowed || (tt.allowed && got != digest) {
				t.Fatalf("unexpected authorization result: %v", err)
			}
		})
	}
}

func TestCorootPrometheusReplayRecordPreservesExactMemoryWindowResult(t *testing.T) {
	record := prometheusReplayRecordFixture()
	legacy, err := record.payload()
	if err != nil || strings.Contains(legacy, `"Memory"`) {
		t.Fatal("standard replay payload changed")
	}

	start := time.Date(2026, 12, 2, 0, 1, 13, 0, time.UTC)
	report := apiservermemory.Observation{
		SourceSHA: record.Source, WindowStart: start, WindowEnd: start.Add(24 * time.Hour),
		Members: 3, APIServerPeakRSSBytes: 120, MinimumNodeAvailableBytes: 41, MaximumSampleGapSeconds: 30,
	}
	for _, tt := range []struct {
		name   string
		memory corootPrometheusArchiveMemory
		valid  bool
	}{
		{"verified full window", corootPrometheusArchiveMemory{corootPrometheusMemoryVerified, report}, true},
		{"unverified after cleanup", corootPrometheusArchiveMemory{Status: corootPrometheusMemoryUnverified}, true},
		{"partial report marked unverified", corootPrometheusArchiveMemory{corootPrometheusMemoryUnverified, report}, false},
		{"unsupported status", corootPrometheusArchiveMemory{Status: "ok"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			record.Memory = tt.memory
			raw, err := record.payload()
			if (err == nil) != tt.valid || (tt.valid && !strings.Contains(raw, `"Memory"`)) {
				t.Fatalf("unexpected archival proof disposition: %v", err)
			}
			if !tt.valid {
				return
			}
			checkpoint := object{"apiVersion": "v1", "kind": "ConfigMap", "metadata": object{
				"name": corootPrometheusReplayJournalPrefix + record.Run, "namespace": "longhorn-system", "resourceVersion": "3",
				"uid": prometheusTestIdentity("", 82).UID, "annotations": object{corootPrometheusReplayOwner: record.Run + ":" + record.Source},
			}, "data": object{"record": raw}}
			got, digest, err := readCorootPrometheusReplayRecord(checkpoint)
			if err != nil || got != record || !retentionDigest.MatchString(digest) {
				t.Fatalf("archive result did not survive cleanup readback: %v", err)
			}
		})
	}
	record.Memory = corootPrometheusArchiveMemory{corootPrometheusMemoryVerified, report}
	if record.Memory.valid(record.Source, start) {
		t.Fatal("a snapshot that began before the window ended accepted the comparison")
	}
	for _, mutation := range []struct {
		name   string
		change func(*apiservermemory.Observation)
	}{
		{"shifted interval", func(o *apiservermemory.Observation) { o.WindowEnd = o.WindowEnd.Add(-time.Hour) }},
		{"wrong source", func(o *apiservermemory.Observation) { o.SourceSHA = strings.Repeat("d", 40) }},
		{"long sample gap", func(o *apiservermemory.Observation) { o.MaximumSampleGapSeconds = 61 }},
		{"missing control plane", func(o *apiservermemory.Observation) { o.Members = 0 }},
	} {
		t.Run(mutation.name, func(t *testing.T) {
			changed := record
			mutation.change(&changed.Memory.Observation)
			if _, err := changed.payload(); err == nil {
				t.Fatal("invalid historical evidence was accepted")
			}
		})
	}
}
