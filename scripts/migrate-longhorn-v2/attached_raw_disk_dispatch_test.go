package main

import (
	"io"
	"maps"
	"net/http"
	"strings"
	"testing"
)

func TestAttachedV2CapacityRequiresTheExactFirstAttemptScope(t *testing.T) {
	const source = "0123456789abcdef0123456789abcdef01234567"
	base := map[string]string{
		"GITHUB_ACTIONS": "true", "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REF": "refs/heads/main",
		"GITHUB_REPOSITORY": "devantler-tech/platform", "GITHUB_RUN_ATTEMPT": "1", "RUNNER_ENVIRONMENT": "github-hosted",
		"GITHUB_WORKFLOW_REF": "devantler-tech/platform/.github/workflows/prepare-longhorn-v2-node.yaml@refs/heads/main",
		"GITHUB_SHA":          source, "GITHUB_RUN_ID": "500", "LONGHORN_V2_OPERATION": observeAttachedV2Capacity,
		"LONGHORN_V2_NODE": "temporary-v1-1", "LONGHORN_V2_CONFIRM": observeAttachedV2Capacity + ":temporary-v1-1:123:" + source + ":49",
	}
	for _, trial := range []struct {
		name, key, value string
	}{
		{name: "accepted first attempt"},
		{name: "different node", key: "LONGHORN_V2_NODE", value: "temporary-v1-2"},
		{name: "permanent worker", key: "LONGHORN_V2_NODE", value: "prod-worker-1"},
		{name: "reserve worker", key: "LONGHORN_V2_NODE", value: "temporary-v2-1"},
		{name: "attempt owns its own candidate", key: "GITHUB_RUN_ID", value: "123"},
		{name: "retry", key: "GITHUB_RUN_ATTEMPT", value: "2"},
		{name: "branch", key: "GITHUB_REF", value: "refs/heads/feature"},
		{name: "unexpected database", key: "LONGHORN_V2_DATABASE", value: "openbao"},
		{name: "unbounded size", key: "LONGHORN_V2_CONFIRM", value: observeAttachedV2Capacity + ":temporary-v1-1:123:" + source + ":10001"},
	} {
		t.Run(trial.name, func(t *testing.T) {
			env := maps.Clone(base)
			if trial.key != "" {
				env[trial.key] = trial.value
			}
			plan, err := authorizeAttachedV2Capacity(func(key string) string { return env[key] })
			if trial.key == "" {
				if err != nil || plan.Run != "123" || plan.Source != source || plan.SizeGB != 49 || plan.VolumeID != 0 || plan.ServerID != 0 {
					t.Fatalf("the exact read scope was lost: %v", err)
				}
			} else if err == nil {
				t.Fatal("an altered scope was accepted")
			}
		})
	}
}

func TestAttachedV2LookupUsesOnlyTheOwnedVolumeOnTheBoundWorker(t *testing.T) {
	const source = "0123456789abcdef0123456789abcdef01234567"
	const volumes = `"volumes":[{"id":121,"assignee":{"type":"server","id":321},"size":49,"labels":{"longhorn-v2-attachment-run":"123","longhorn-v2-attachment-source":"` + source + `"}},{"id":122,"assignee":{"type":"server","id":322},"size":51,"labels":{"longhorn-v2-attachment-run":"123","longhorn-v2-attachment-source":"` + source + `"}}]`
	const page = `"meta":{"pagination":{"page":1,"per_page":50,"previous_page":null,"next_page":null,"last_page":1,"total_entries":2}}`
	raw := "{" + volumes + "," + page + "}"
	plan := attachedRawDiskPlan{Run: "123", Source: source, ServerID: 321, SizeGB: 49}

	for _, trial := range []struct {
		name, input string
		accepted    bool
	}{
		{name: "one match on the selected worker", input: raw, accepted: true},
		{name: "incomplete pagination", input: strings.Replace(raw, `"next_page":null`, `"next_page":2`, 1)},
		{name: "missing next page marker", input: strings.Replace(raw, `"next_page":null,`, "", 1)},
		{name: "missing previous page marker", input: strings.Replace(raw, `"previous_page":null,`, "", 1)},
		{name: "unconfirmed page bound", input: strings.Replace(raw, `"per_page":50`, `"per_page":1`, 1)},
		{name: "unknown total", input: strings.Replace(raw, `"total_entries":2`, `"total_entries":null`, 1)},
		{name: "two devices on selected worker", input: strings.Replace(raw, `"id":322`, `"id":321`, 1)},
		{name: "wrong provisioned size", input: strings.Replace(raw, `"size":49`, `"size":48`, 1)},
		{name: "different owner", input: strings.Replace(raw, source, strings.Repeat("a", 40), 1)},
		{name: "same handle twice", input: strings.Replace(raw, `"id":122`, `"id":121`, 1)},
		{name: "case aliased response", input: strings.Replace(raw, `"volumes"`, `"Volumes"`, 1)},
		{name: "missing server assignee", input: strings.Replace(raw, `"type":"server","id":321`, `"type":"placement_group","id":321`, 1)},
	} {
		t.Run(trial.name, func(t *testing.T) {
			transport := openBaoProviderTransport(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet || req.URL.Host != "api.hetzner.cloud" || req.URL.Path != "/v1/volumes" ||
					req.URL.Query().Get("label_selector") != "longhorn-v2-attachment-run=123,longhorn-v2-attachment-source="+source ||
					req.URL.Query().Get("per_page") != "50" || req.URL.Query().Get("page") != "1" ||
					req.Body != nil || req.Header.Get("Authorization") != "Bearer synthetic-token" {
					t.Fatal("provider lookup escaped the labeled read")
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(trial.input))}, nil
			})
			id, err := readOwnedAttachedVolume(t.Context(), transport, "synthetic-token", plan)
			if trial.accepted != (err == nil) || trial.accepted && id != 121 || !trial.accepted && id != 0 {
				t.Fatalf("read returned id=%d, error=%v", id, err)
			}
		})
	}
}

func TestAttachedV2CapacityAllowsOnlyScopedObservationCommands(t *testing.T) {
	for _, trial := range []struct {
		program string
		tail    []string
		allow   bool
	}{
		{"kubectl", []string{"get", "--raw=/api/v1/persistentvolumes"}, true},
		{"kubectl", []string{"get", attachedV2SourceKind, "flux-system", "--output=json", "--namespace=flux-system"}, true},
		{"kubectl", []string{"get", "configmap", temporaryReserveJournal, "--output=json", "--namespace=longhorn-system", "--ignore-not-found"}, true},
		{"kubectl", []string{"get", "configmap", "longhorn-v2-prepare-temporary-v1-1-f00000000000004", "--output=json", "--namespace=longhorn-system"}, true},
		{"kubectl", []string{"get", "configmap", "longhorn-v2-prepare-temporary-v1-2-f00000000000004", "--output=json", "--namespace=longhorn-system"}, true},
		{"kubectl", []string{"get", "configmap", "longhorn-v2-prepare-temporary-v1-1-f00000000000004", "--output=json", "--namespace=flux-system"}, false},
		{"kubectl", []string{"get", "configmap", "longhorn-v2-prepare-temporary-v1-3-f00000000000004", "--output=json", "--namespace=longhorn-system"}, false},
		{"kubectl", []string{"get", "configmap", "longhorn-v2-prepare-temporary-v1-1-z00000000000004", "--output=json", "--namespace=longhorn-system"}, false},
		{"kubectl", []string{"delete", "--raw=/api/v1/persistentvolumes"}, false},
		{"kubectl", []string{"get", "--raw=/api/v1/secrets"}, false},
		{"kubectl", []string{"get", attachedV2SourceKind, "unknown", "--output=json", "--namespace=flux-system"}, false},
		{"kubectl", []string{"get", "configmap", "foreign", "--output=json", "--namespace=longhorn-system"}, false},
		{"kubectl", []string{"get", "secret", "unknown", "--output=json", "--namespace=longhorn-system"}, false},
	} {
		args := append([]string{"--context=admin@prod", "--request-timeout=20s"}, trial.tail...)
		if got := attachedV2CapacityReadAllowed(trial.program, args); got != trial.allow {
			t.Errorf("%s %v allowed = %t", trial.program, trial.tail, got)
		}
	}
}
