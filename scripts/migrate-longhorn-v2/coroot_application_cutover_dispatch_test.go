package main

import (
	"strings"
	"testing"
)

func TestCorootApplicationCutoverDispatchRequiresAnExactProtectedScope(t *testing.T) {
	source, digest := strings.Repeat("a", 40), strings.Repeat("b", 64)
	for _, trial := range []struct {
		name, operation, confirmation string
		change                        func(map[string]string)
		want                          bool
	}{
		{"observe", corootApplicationPreflightOperation, corootApplicationPreflightOperation + ":0", nil, true},
		{"migrate", corootApplicationMigrateOperation, corootApplicationMigrateOperation + ":1:" + digest, nil, true},
		{"resume", corootApplicationResumeOperation, corootApplicationResumeOperation + ":0:" + digest + ":71234567890", nil, true},
		{"rollback", corootApplicationRollbackOperation, corootApplicationRollbackOperation + ":0:" + digest + ":71234567890", nil, true},
		{"mismatched operation", corootApplicationRollbackOperation, corootApplicationResumeOperation + ":0:" + digest + ":71234567890", nil, false},
		{"another ordinal", corootApplicationMigrateOperation, corootApplicationMigrateOperation + ":2:" + digest, nil, false},
		{"missing prior run", corootApplicationResumeOperation, corootApplicationResumeOperation + ":0:" + digest, nil, false},
		{"retry attempt", corootApplicationPreflightOperation, corootApplicationPreflightOperation + ":0", func(env map[string]string) {
			env["GITHUB_RUN_ATTEMPT"] = "2"
		}, false},
		{"unintended target", corootApplicationMigrateOperation, corootApplicationMigrateOperation + ":1:" + digest, func(env map[string]string) {
			env["LONGHORN_V2_NODE"] = "prod-worker-1"
		}, false},
	} {
		t.Run(trial.name, func(t *testing.T) {
			env := map[string]string{
				"GITHUB_ACTIONS": "true", "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REF": "refs/heads/main",
				"GITHUB_REPOSITORY": "devantler-tech/platform", "GITHUB_RUN_ATTEMPT": "1", "RUNNER_ENVIRONMENT": "github-hosted",
				"GITHUB_WORKFLOW_REF": "devantler-tech/platform/.github/workflows/prepare-longhorn-v2-node.yaml@refs/heads/main",
				"GITHUB_SHA":          source, "GITHUB_RUN_ID": "71234567891", "LONGHORN_V2_OPERATION": trial.operation,
				"LONGHORN_V2_CONFIRM": trial.confirmation,
			}
			if trial.change != nil {
				trial.change(env)
			}
			if _, err := authorizeCorootApplicationCutover(func(key string) string { return env[key] }); (err == nil) != trial.want {
				t.Fatalf("workflow admission error=%v, allowed=%v", err, trial.want)
			}
		})
	}
}

func TestCorootApplicationCutoverObserverAllowsOnlyReadCommands(t *testing.T) {
	const kubeContext, kubeTimeout = "--context=admin@prod", "--request-timeout=20s"
	for _, trial := range []struct {
		program string
		args    []string
		want    bool
	}{
		{"kubectl", []string{kubeContext, kubeTimeout, "auth", "whoami", "--output=json"}, true},
		{"kubectl", []string{kubeContext, kubeTimeout, "get", "pods", "--output=json", "--all-namespaces"}, true},
		{"kubectl", []string{kubeContext, kubeTimeout, "get", "configmap", "longhorn-v2-coroot-app-0", "--output=json", "--namespace=longhorn-system", "--ignore-not-found"}, true},
		{"kubectl", []string{kubeContext, kubeTimeout, "create", "pod", "--output=json"}, false},
		{"kubectl", []string{kubeContext, kubeTimeout, "get", "secret", "--output=json", "--namespace=observability"}, false},
		{"kubectl", []string{kubeContext, kubeTimeout, "get", "pods", "--output=json", "--namespace=observability", "--raw=/api"}, false},
		{"talosctl", []string{"--nodes=10.0.0.8", "get", "volumestatus", "EPHEMERAL", "--output=json"}, true},
		{"talosctl", []string{"--nodes=10.0.0.8", "reboot", "--output=json"}, false},
		{"talosctl", []string{"--nodes=192.0.2.1", "get", "disks", "--output=json"}, false},
		{"gh", []string{"api", "repos/devantler-tech/platform/actions/runs/71234567890/attempts/1"}, true},
		{"gh", []string{"api", "repos/devantler-tech/platform/actions/runs/71234567890/cancel"}, false},
	} {
		if got := corootApplicationCutoverReadAllowed(trial.program, trial.args...); got != trial.want {
			t.Fatalf("%s %v allowed=%v, want %v", trial.program, trial.args, got, trial.want)
		}
	}
}
