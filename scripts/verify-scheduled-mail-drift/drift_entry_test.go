package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/devantler-tech/platform/internal/maildrift"
)

func TestScheduledMailDriftRefusesUnconfirmedAccess(t *testing.T) {
	env := map[string]string{
		"GITHUB_REPOSITORY":       "devantler-tech/platform",
		"GITHUB_EVENT_NAME":       "workflow_dispatch",
		"GITHUB_REF":              "refs/heads/main",
		"GITHUB_RUN_ATTEMPT":      "1",
		"GITHUB_ACTOR":            "devantler",
		"GITHUB_TRIGGERING_ACTOR": "devantler",
		"RUNNER_ENVIRONMENT":      "github-hosted",
		"GITHUB_WORKFLOW_REF":     "devantler-tech/platform/.github/workflows/verify-scheduled-mail-drift.yaml@refs/heads/main",
		"PROD_OPERATION":          driftOperation,
		"PROD_OPERATION_CONFIRM":  driftOperation,
		"GITHUB_RUN_ID":           "123456789",
	}
	for _, trial := range []struct {
		name, change, value, key string
		wantCode                 int
		wantOutput               string
	}{
		{name: "unauthorized actor", change: "GITHUB_TRIGGERING_ACTOR", value: "different",
			key: "API_test_writer_fixture_only", wantCode: 3, wantOutput: "stage=dispatch-or-writer-key"},
		{name: "different workflow", change: "GITHUB_WORKFLOW_REF", value: "elsewhere",
			key: "API_test_writer_fixture_only", wantCode: 3, wantOutput: "stage=dispatch-or-writer-key"},
		{name: "second attempt", change: "GITHUB_RUN_ATTEMPT", value: "2",
			key: "API_test_writer_fixture_only", wantCode: 3, wantOutput: "stage=dispatch-or-writer-key"},
		{name: "malformed writer", key: "malformed", wantCode: 3, wantOutput: "stage=dispatch-or-writer-key"},
		{name: "pod writer outside the window", wantCode: 1, wantOutput: "outside the safe lead time"},
		{name: "outside the window", key: "API_test_writer_fixture_only", wantCode: 1, wantOutput: "outside the safe lead time"},
	} {
		t.Run(trial.name, func(t *testing.T) {
			lookup := func(name string) string {
				if trial.change == name {
					return trial.value
				}
				return env[name]
			}
			run := func(context.Context, ...string) ([]byte, error) {
				t.Fatal("refused dispatch called Kubernetes")
				return nil, nil
			}
			var output bytes.Buffer
			key := []byte(trial.key)
			code := runDriftEntry(t.Context(), lookup, key, run, nil, nil, func() time.Time {
				return time.Date(2026, 12, 6, 2, 20, 0, 0, time.UTC)
			}, &output)
			if code != trial.wantCode || !strings.Contains(output.String(), trial.wantOutput) ||
				strings.Contains(output.String(), "API_") || !bytes.Equal(key, make([]byte, len(key))) {
				t.Fatalf("unexpected refusal code=%d output=%q", code, &output)
			}
		})
	}
}

func TestScheduledMailDriftRequiresStagedWriterThroughCleanup(t *testing.T) {
	target := time.Date(2026, 12, 6, 2, 37, 0, 0, time.UTC)
	now := func() time.Time { return target.Add(-time.Minute) }
	last := target.Add(-time.Hour)
	const ns = "private-mail"
	const exercise = "mail-drift-exercise-12345-12abcd3456abcd78"
	image := "ghcr.io/devantler-tech/platform-private-mail-bootstrap@sha256:" + strings.Repeat("a", 64)
	cron := driftCron{Metadata: metadata{
		Name: driftCronName, Namespace: ns, UID: "10000000-0000-0000-0000-000000000001",
	}}
	cron.Spec.Schedule = "37 * * * *"
	cron.Status.LastScheduleTime = last
	cron.Spec.JobTemplate.Spec = driftJobSpec{BackoffLimit: new(int), Template: driftPodTemplate{Spec: map[string]any{
		"automountServiceAccountToken": false,
		"containers": []any{map[string]any{
			"name": "check", "image": image,
			"command": []string{"/usr/local/bin/private-mail-bootstrap", "check",
				"--url=http://$(PRIVATE_MAIL_MANAGEMENT_SERVICE_HOST):8080", "--api-key"},
		}},
	}}}
	baseline := driftJob{
		Spec: cron.Spec.JobTemplate.Spec,
		Status: driftJobStatus{Succeeded: 1, StartTime: last,
			Conditions: []struct{ Type, Status string }{{Type: "Complete", Status: "True"}}},
	}
	baseline.Metadata.metadata = metadata{
		Name: driftJobName(last), Namespace: ns, UID: "20000000-0000-0000-0000-000000000002",
	}
	baseline.Metadata.Annotations = map[string]string{"batch.kubernetes.io/cronjob-scheduled-timestamp": last.Format(time.RFC3339)}
	baseline.Metadata.OwnerReferences = []driftOwner{{
		APIVersion: "batch/v1", Kind: "CronJob", Name: driftCronName, UID: cron.Metadata.UID, Controller: true,
	}}
	expiry := func(afterTick time.Duration) string { return target.Add(afterTick).Format(time.RFC3339) }
	for _, trial := range []struct {
		name, until string
		lookup      bool
	}{
		{name: "unknown expiry"},
		{name: "noncanonical expiry", until: "2026-12-06T02:45:00+00:00"},
		{name: "expires during observation", until: expiry(time.Minute)},
		{name: "expires during cleanup", until: expiry(2*time.Minute + time.Second)},
		{name: "expires at cleanup deadline", until: expiry(2*time.Minute + driftCleanupTimeout)},
		{name: "valid through cleanup", until: expiry(2*time.Minute + driftCleanupTimeout + time.Second), lookup: true},
	} {
		t.Run(trial.name, func(t *testing.T) {
			servingPod := fmt.Appendf(nil, `{
				"metadata":{"name":"private-mail-0","namespace":"private-mail","uid":"30000000-0000-0000-0000-000000000003",
					"ownerReferences":[{"apiVersion":"apps/v1","kind":"StatefulSet","name":"private-mail",
						"uid":"40000000-0000-0000-0000-000000000004","controller":true}]},
				"spec":{"initContainers":[{"name":"configure","env":[{"name":"TZ","value":"UTC"},{"name":%q,"value":%q}]}],
					"volumes":[{"name":%q,"emptyDir":{"medium":"Memory","sizeLimit":"1Mi"}}],
					"containers":[{"name":"private-mail","image":%q,"command":["/usr/local/bin/stalwart"],
						"args":["--config","/etc/stalwart/config.json"],
						"env":[{"name":"STALWART_PUBLIC_URL","value":"https://stalwart.platform.devantler.tech"}],
						"volumeMounts":[{"name":%q,"mountPath":%q,"readOnly":true}]}]},
				"status":{"containerStatuses":[{"name":"private-mail","ready":true,"containerID":"fixture-container",
					"imageID":"fixture-image-id","state":{"running":{"startedAt":"2026-12-06T02:20:00Z"}}}]}
			}`, maildrift.WriterUntilEnv, trial.until, maildrift.WriterVolume, image, maildrift.WriterVolume, maildrift.WriterDir)
			run := func(_ context.Context, args ...string) ([]byte, error) {
				if args[3] == "logs" {
					return []byte(maildrift.CapabilityLog + "\n" + driftClearLog), nil
				}
				switch args[4] {
				case "cronjob":
					return json.Marshal(cron)
				case "job":
					return json.Marshal(baseline)
				case "pod":
					return servingPod, nil
				default:
					t.Fatalf("unexpected Kubernetes request: %v", args)
					return nil, nil
				}
			}
			lookups := 0
			send := func(_ context.Context, input []byte, _ ...string) ([]byte, error) {
				if !strings.Contains(string(input), "x:OAuthClient/query") || strings.Contains(string(input), "x:OAuthClient/set") {
					t.Fatal("only the initial read should be attempted")
				}
				lookups++
				return nil, nil
			}
			err := collectScheduledMailDrift(t.Context(), exercise, nil, run, send, nil, now)
			if trial.lookup {
				if lookups != 1 || err == nil || !strings.Contains(err.Error(), "registration absence") {
					t.Fatalf("expected to reach the initial read, got %d calls and %v", lookups, err)
				}
			} else if lookups != 0 || err == nil || !strings.Contains(err.Error(), "through observation and cleanup") {
				t.Fatalf("expected lifetime refusal before any JMAP request, got %d calls and %v", lookups, err)
			}
		})
	}
}
