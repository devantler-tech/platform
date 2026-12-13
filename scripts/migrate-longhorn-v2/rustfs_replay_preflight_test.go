package main

import (
	"strings"
	"testing"
)

func TestRustFSReplayScopeRefusesAnOutstandingAllocation(t *testing.T) {
	namespace := rustFSReplayNamespacePrefix + "12345678901"
	backupReceipt := object{"metadata": object{"name": namespace}, "status": object{"phase": "Completed"}}
	if !replayScopeClear(rustFSReplayNamespacePrefix, rustFSReplayOwner, nil, nil, []object{backupReceipt}, nil) {
		t.Fatal("a completed archive receipt should not block an isolated replay")
	}
	pv := object{"spec": object{"claimRef": object{"namespace": namespace}}}
	if replayScopeClear(rustFSReplayNamespacePrefix, rustFSReplayOwner, nil, []object{pv}, []object{backupReceipt}, nil) {
		t.Fatal("an orphaned replay PV must keep the next replay closed")
	}
	transfer := object{"spec": object{"pod": object{"namespace": namespace}}, "status": object{"phase": "InProgress"}}
	if replayScopeClear(rustFSReplayNamespacePrefix, rustFSReplayOwner, nil, nil, []object{backupReceipt}, []object{transfer}) {
		t.Fatal("an outstanding restore can still allocate or write scratch data")
	}
}

func TestRustFSReplayWriteRequiresTheProtectedWitnessConfirmation(t *testing.T) {
	const earlierRun = "12345678901"
	const currentRun = "12345678902"
	digest := strings.Repeat("b", 64)
	for _, tt := range []struct {
		name, op, confirmation, ref, attempt, node string
		ok                                         bool
	}{
		{"reader", rustFSReplayObserveOperation, rustFSReplayObserveOperation + ":" + earlierRun, "refs/heads/main", "1", "", true},
		{"writer", rustFSReplayOperation, rustFSReplayOperation + ":" + earlierRun + ":" + digest, "refs/heads/main", "1", "", true},
		{"write without a witness", rustFSReplayOperation, rustFSReplayOperation + ":" + earlierRun, "refs/heads/main", "1", "", false},
		{"non-main write", rustFSReplayOperation, rustFSReplayOperation + ":" + earlierRun + ":" + digest, "refs/heads/feature", "1", "", false},
		{"retry without a fresh attempt", rustFSReplayOperation, rustFSReplayOperation + ":" + earlierRun + ":" + digest, "refs/heads/main", "2", "", false},
		{"current workflow as historical evidence", rustFSReplayObserveOperation, rustFSReplayObserveOperation + ":" + currentRun, "refs/heads/main", "1", "", false},
		{"injected node selection", rustFSReplayOperation, rustFSReplayOperation + ":" + earlierRun + ":" + digest, "refs/heads/main", "1", "prod-worker-1", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := map[string]string{
				"GITHUB_ACTIONS": "true", "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REF": tt.ref,
				"GITHUB_REPOSITORY": "devantler-tech/platform", "GITHUB_RUN_ATTEMPT": tt.attempt, "RUNNER_ENVIRONMENT": "github-hosted",
				"GITHUB_WORKFLOW_REF": "devantler-tech/platform/.github/workflows/prepare-longhorn-v2-node.yaml@refs/heads/main",
				"GITHUB_RUN_ID":       currentRun, "GITHUB_SHA": strings.Repeat("a", 40),
				"LONGHORN_V2_OPERATION": tt.op, "LONGHORN_V2_CONFIRM": tt.confirmation, "LONGHORN_V2_NODE": tt.node,
			}
			in, err := authorizeRustFSReplay(func(key string) string { return env[key] }, tt.op)
			if (err == nil) != tt.ok || tt.ok && in.CutoverRun != earlierRun ||
				tt.ok && tt.op == rustFSReplayOperation && in.Confirmation != digest {
				t.Fatalf("the protected scope did not produce the expected result: %v", err)
			}
		})
	}
}
