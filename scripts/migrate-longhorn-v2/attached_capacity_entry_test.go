package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestAttachedAcquisitionForwardsValidatedIntent(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte("#!/bin/sh\n/bin/cat\n"), 0700); err != nil {
		t.Fatal(err)
	}
	const uid = "8f83a4ea-349f-4968-8da8-ff1a333d4267"
	intent := []byte(`{"apiVersion":"v1","kind":"ConfigMap","immutable":true,
		"metadata":{"name":"platform-longhorn-v2-capacity-temporary-v1-1","namespace":"longhorn-system"},
		"data":{"run":"123","source":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"artifact":"sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		"activation":"` + uid + `","selection":"temporary-v1-1","nodeUID":"` + uid + `","bootID":"` + uid + `",
		"providerID":"hcloud://12","providerGB":"56"}}`)
	args := []string{"--context=admin@prod", "--request-timeout=20s", "create", "--filename=/dev/stdin", "--output=json"}
	got, err := attachedCapacityAcquireCommand(t.Context(), intent, "kubectl", args...)
	if err != nil || string(got) != string(intent) {
		t.Fatalf("the validated create did not receive its exact stdin: read %d bytes, err = %v", len(got), err)
	}
	if _, err := attachedCapacityAcquireCommand(t.Context(), []byte("{}"), "kubectl", args...); err == nil {
		t.Fatal("an unvalidated create was executed")
	}
}

func TestAttachedCapacityWorkflowEntry(t *testing.T) {
	const entry = "ATTACHED_CAPACITY_TEST_ENTRY"
	if os.Getenv(entry) == "1" {
		os.Args = os.Args[:1]
		main()
		return
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, operation := range []string{observePreparedAttachedV2Capacity, registerAttachedV2Capacity, enableAttachedV2Capacity} {
		t.Run(operation, func(t *testing.T) {
			confirmation := operation + ":temporary-v1-1:123:" + strings.Repeat("a", 40)
			if operation == registerAttachedV2Capacity {
				confirmation += ":" + strings.Repeat("b", 64)
			}
			cmd := exec.CommandContext(t.Context(), binary, "-test.run=^TestAttachedCapacityWorkflowEntry$")
			cmd.Dir = t.TempDir()
			cmd.Env = []string{
				"PATH=" + t.TempDir(), entry + "=1",
				"GITHUB_ACTIONS=true", "GITHUB_EVENT_NAME=workflow_dispatch", "GITHUB_REF=refs/heads/main",
				"GITHUB_REPOSITORY=devantler-tech/platform", "GITHUB_RUN_ATTEMPT=1", "RUNNER_ENVIRONMENT=github-hosted",
				"GITHUB_WORKFLOW_REF=devantler-tech/platform/.github/workflows/prepare-longhorn-v2-node.yaml@refs/heads/main",
				"GITHUB_SHA=" + strings.Repeat("c", 40), "GITHUB_RUN_ID=500", "GITHUB_ACTOR=devantler",
				"LONGHORN_V2_OPERATION=" + operation, "LONGHORN_V2_NODE=temporary-v1-1", "LONGHORN_V2_CONFIRM=" + confirmation,
			}
			if coverDir := os.Getenv("GOCOVERDIR"); coverDir != "" {
				cmd.Env = append(cmd.Env, "GOCOVERDIR="+coverDir)
			}
			log, err := cmd.CombinedOutput()
			if err == nil || strings.TrimSpace(string(log)) != "Reviewed capacity configuration is unreadable." {
				t.Fatalf("valid confirmation did not reach configuration loading: %s (%v)", log, err)
			}
		})
	}
}
