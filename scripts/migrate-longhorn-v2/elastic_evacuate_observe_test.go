package main

import (
	"strings"
	"testing"
)

func TestElasticEvacuationObservationRequiresExactProtectedInput(t *testing.T) {
	const uid = "12345678-1234-1234-1234-123456789012"
	const otherUID = "12345678-1234-1234-1234-123456789013"
	const sha = "0123456789012345678901234567890123456789"
	confirm := strings.Join([]string{observeElasticEvacuationOperation, "autoscale-cx43-a", uid, otherUID, "1234", uid, "29", sha}, ":")
	settings := map[string]string{
		"LONGHORN_V2_OPERATION": observeElasticEvacuationOperation, "LONGHORN_V2_CONFIRM": confirm,
		"GITHUB_ACTIONS": "true", "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REF": "refs/heads/main",
		"GITHUB_REPOSITORY": "devantler-tech/platform", "GITHUB_RUN_ATTEMPT": "1", "RUNNER_ENVIRONMENT": "github-hosted",
		"GITHUB_WORKFLOW_REF": "devantler-tech/platform/.github/workflows/prepare-longhorn-v2-node.yaml@refs/heads/main",
		"GITHUB_SHA":          sha, "GITHUB_RUN_ID": "30",
	}
	getenv := func(key string) string { return settings[key] }
	observation, err := authorizeElasticEvacuationObservation(getenv)
	if err != nil || observation != (elasticEvacuationTarget{
		Node: "autoscale-cx43-a", NodeUID: uid, BootID: otherUID, StorageUID: uid,
		ProviderID: "hcloud://1234", Ownership: "29:" + sha,
	}) {
		t.Fatalf("the exact protected identity was not accepted: %v", err)
	}
	for _, trial := range []struct{ field, value string }{
		{"GITHUB_RUN_ATTEMPT", "2"},
		{"GITHUB_REF", "refs/heads/work"},
		{"LONGHORN_V2_NODE", "prod-worker-1"},
		{"LONGHORN_V2_CONFIRM", strings.Replace(confirm, "autoscale-cx43-a", "prod-worker-1", 1)},
		{"LONGHORN_V2_CONFIRM", strings.Replace(confirm, "1234:"+uid, "hcloud://1234:"+uid, 1)},
	} {
		changed := func(key string) string {
			if key == trial.field {
				return trial.value
			}
			return getenv(key)
		}
		if _, err := authorizeElasticEvacuationObservation(changed); err == nil {
			t.Errorf("unsafe value accepted for %s", trial.field)
		}
	}
}

func TestElasticEvacuationProductionReadBoundary(t *testing.T) {
	for _, trial := range []struct {
		args []string
		ok   bool
	}{
		{[]string{"get", "pods", "--output=json", "--all-namespaces"}, true},
		{[]string{"get", "validatingadmissionpolicy", "storage-test", "--output=json"}, true},
		{[]string{"get", "node", "autoscale-cx43-a", "--output=json"}, true},
		{[]string{"get", "nodes.longhorn.io", "autoscale-cx43-a", "--output=json", "--namespace=longhorn-system"}, true},
		{[]string{"get", "nodes.longhorn.io", "--output=json", "--all-namespaces"}, false},
		{[]string{"get", "pods", "--output=json", "--all-namespaces", "--raw=/api/v1/secrets"}, false},
		{[]string{"get", "secrets", "--output=json", "--all-namespaces"}, false},
		{[]string{"patch", "node", "autoscale-cx43-a", "--output=json"}, false},
	} {
		args := append([]string{"--context=admin@prod", "--request-timeout=20s"}, trial.args...)
		if actual := elasticEvacuationReadAllowed("kubectl", args...); actual != trial.ok {
			t.Errorf("read permission for %v = %t, want %t", trial.args, actual, trial.ok)
		}
	}
}
