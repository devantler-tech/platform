package main

import (
	"strings"
	"testing"
)

func TestFleetDMWorkflowRequiresAnExactStageOrPreviousOwner(t *testing.T) {
	sha, digest := strings.Repeat("a", 40), strings.Repeat("b", 64)
	for _, test := range []struct {
		name, operation, confirmation, ref, node, stage, previous string
		restore, valid                                            bool
	}{
		{name: "cutover", operation: fleetDMCutoverOperation, confirmation: fleetDMCutoverOperation + ":72001:" + sha + ":" + digest,
			stage: "72001", valid: true},
		{name: "resume", operation: fleetDMResumeOperation, confirmation: fleetDMResumeOperation + ":72002", previous: "72002", valid: true},
		{name: "recover original", operation: fleetDMRestoreOperation, confirmation: fleetDMRestoreOperation + ":72002",
			previous: "72002", restore: true, valid: true},
		{name: "no stage scope", operation: fleetDMCutoverOperation, confirmation: fleetDMCutoverOperation + ":72001:" + sha},
		{name: "long run ID", operation: fleetDMResumeOperation, confirmation: fleetDMResumeOperation + ":9999999999999999999"},
		{name: "wrong mode", operation: fleetDMResumeOperation, confirmation: fleetDMRestoreOperation + ":72002"},
		{name: "branch", operation: fleetDMResumeOperation, confirmation: fleetDMResumeOperation + ":72002", ref: "refs/heads/feature"},
		{name: "target", operation: fleetDMRestoreOperation, confirmation: fleetDMRestoreOperation + ":72002", node: "another-host"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ref := test.ref
			if ref == "" {
				ref = "refs/heads/main"
			}
			env := map[string]string{
				"GITHUB_ACTIONS": "true", "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REF": ref,
				"GITHUB_REPOSITORY": "devantler-tech/platform", "GITHUB_RUN_ATTEMPT": "1", "RUNNER_ENVIRONMENT": "github-hosted",
				"GITHUB_WORKFLOW_REF": "devantler-tech/platform/.github/workflows/prepare-longhorn-v2-node.yaml@refs/heads/main",
				"GITHUB_SHA":          strings.Repeat("c", 40), "GITHUB_RUN_ID": "72003",
				"LONGHORN_V2_CONFIRM": test.confirmation, "LONGHORN_V2_OPERATION": test.operation, "LONGHORN_V2_NODE": test.node,
				"LONGHORN_FLEETDM_RESUME_SOURCE": strings.Repeat("d", 40),
				"LONGHORN_FLEETDM_RESUME_DIGEST": "sha256:" + digest,
			}
			input, err := authorizeFleetDMCutover(func(key string) string { return env[key] }, test.operation)
			if (err == nil) != test.valid {
				t.Fatalf("unexpected authorization result: %v", err)
			}
			if !test.valid {
				return
			}
			if input.StageRun != test.stage || input.PreviousRun != test.previous || input.RestoreOriginal != test.restore ||
				test.stage != "" && (input.StageSource != sha || input.Confirmation != digest) {
				t.Fatal("the protected workflow accepted a different migration scope")
			}
			if test.operation == fleetDMResumeOperation &&
				(input.DispatchSource != env["GITHUB_SHA"] || input.RuntimeSource != env["LONGHORN_FLEETDM_RESUME_SOURCE"]) {
				t.Fatal("the queued recovery lost its dispatch or verified runtime revision")
			}
		})
	}
}

func TestFleetDMOriginalRecoveryStopsAtTheClaimReleaseBoundary(t *testing.T) {
	for _, phase := range []string{"stop-requested", "stop-verified", "copy-requested", "copy-release-requested", "copy-verified", "copy-detached", "rebind-requested",
		"release-claims-requested", "claims-released", "replacement-bound", "writer-start-requested", "serving-v2"} {
		t.Run(phase, func(t *testing.T) {
			record := fleetDMCutoverRecord{Phase: phase}
			requested := record
			requested.Recovery = fleetDMOriginalRecoveryRequested
			advance := requested
			advance.Recovery = fleetDMOriginalRecoveryStarted
			finish := advance
			finish.Recovery = fleetDMOriginalRecoveryComplete
			switch phase {
			case "stop-requested", "stop-verified", "copy-requested", "copy-release-requested", "copy-verified", "copy-detached", "rebind-requested":
				if !validFleetDMOriginalRecovery(requested) || !record.acceptsOriginalRecovery(requested) ||
					!requested.acceptsOriginalRecovery(advance) || !advance.acceptsOriginalRecovery(finish) ||
					requested.acceptsOriginalRecovery(finish) || finish.acceptsOriginalRecovery(record) {
					t.Fatal("original recovery did not require a separate request and verified writer")
				}
				pending := requested
				pending.Copy.Pending = "pod"
				if validFleetDMOriginalRecovery(pending) {
					t.Fatal("recovery accepted a copy whose creation result is unknown")
				}
			default:
				if validFleetDMOriginalRecovery(requested) {
					t.Fatal("original recovery could discard a newer write")
				}
			}
		})
	}
}

func TestFleetDMPreviousAttemptUsesItsDispatchRevision(t *testing.T) {
	dispatched, observed := strings.Repeat("a", 40), strings.Repeat("b", 40)
	journal := fleetDMCutoverRecord{AttemptSource: observed, AttemptDispatchSource: dispatched}
	if journal.workflowSource() != dispatched {
		t.Fatal("the previous workflow must be authenticated at its dispatch SHA")
	}
	journal.AttemptDispatchSource = ""
	if journal.workflowSource() != observed {
		t.Fatal("a legacy journal must still authenticate its original workflow")
	}
}
