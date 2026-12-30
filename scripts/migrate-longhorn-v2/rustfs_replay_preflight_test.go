package main

import (
	"strings"
	"testing"
)

func TestRustFSReplayUsesTheSettledCapacityOfTheRecordedClaim(t *testing.T) {
	stage := rustFSStageFixture()
	stage.Claim = benchmarkResource{Name: rustFSTarget, Namespace: rustFSNamespace, UID: rustFSFixtureUID(11)}
	stage.PV = benchmarkResource{Name: "pvc-" + stage.Claim.UID, UID: rustFSFixtureUID(12)}
	for _, trial := range []struct {
		name, request, capacity, wantBytes string
		replaceClaim                       bool
	}{
		{name: "original capacity", request: "10Gi", capacity: "10Gi", wantBytes: "10737418240"},
		{name: "approved expanded capacity", request: "20Gi", capacity: "20Gi", wantBytes: "21474836480"},
		{name: "second approved expansion", request: "30Gi", capacity: "30Gi", wantBytes: "32212254720"},
		{name: "second expansion still in progress", request: "30Gi", capacity: "20Gi"},
		{name: "expansion still in progress", request: "20Gi", capacity: "10Gi"},
		{name: "unreviewed capacity", request: "25Gi", capacity: "25Gi"},
		{name: "replacement claim", request: "20Gi", capacity: "20Gi", replaceClaim: true},
	} {
		t.Run(trial.name, func(t *testing.T) {
			claim := rustFSStageClaim(stage)
			metadata := valueObject(claim, "metadata")
			metadata["uid"], metadata["resourceVersion"] = stage.Claim.UID, "35"
			metadata["labels"] = object{"kustomize.toolkit.fluxcd.io/name": "infrastructure", "kustomize.toolkit.fluxcd.io/namespace": "flux-system"}
			delete(valueObject(claim, "metadata", "annotations"), rustFSStageOwner)
			if trial.replaceClaim {
				metadata["uid"] = rustFSFixtureUID(13)
			}
			valueObject(claim, "spec")["volumeName"] = stage.PV.Name
			valueObject(claim, "spec", "resources", "requests")["storage"] = trial.request
			claim["status"] = object{"phase": "Bound", "capacity": object{"storage": trial.capacity}}

			size, bytes, err := rustFSReplayClaimCapacity(claim, stage)
			if trial.wantBytes == "" {
				if err == nil {
					t.Fatal("an unsettled or unreviewed serving claim was accepted")
				}
				return
			}
			if err != nil || size != trial.request || bytes != trial.wantBytes {
				t.Fatalf("got capacity %q (%q bytes), err=%v", size, bytes, err)
			}
		})
	}
}

func TestRustFSReplayConfirmationBindsTheExpandedCapacity(t *testing.T) {
	var observation rustFSReplayObservation
	baseline, err := observation.confirmation()
	if err != nil {
		t.Fatal(err)
	}
	observation.Archive.ExpandedClaimCapacity = "20Gi"
	expanded, err := observation.confirmation()
	if err != nil || expanded == baseline {
		t.Fatalf("expanded claim capacity did not change the confirmation: %v", err)
	}
	observation.Archive.ExpandedClaimCapacity = "30Gi"
	grown, err := observation.confirmation()
	if err != nil || grown == expanded {
		t.Fatalf("the second expansion did not change the confirmation: %v", err)
	}
	observation.Archive.ExpandedClaimCapacity = "25Gi"
	if _, err := observation.confirmation(); err == nil {
		t.Fatal("an unreviewed capacity was accepted in the replay confirmation")
	}
}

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
