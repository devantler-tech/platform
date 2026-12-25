package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestFleetDMVerifiedShutdownCanReleaseHoldAfterLogCleanup(t *testing.T) {
	requested := time.Date(2026, 12, 3, 21, 28, 0, 0, time.UTC)
	pod, original, status := fleetDMMySQLShutdownFixture(requested)
	stage, source := fleetDMStageCutoverFixture()
	original.Volume = source.Volume
	original.HelmRelease = source.HelmRelease
	original.Node = source.Node
	valueObject(pod, "spec")["nodeName"] = original.Node
	run, sha := "7100002", strings.Repeat("a", 40)
	record := fleetDMCutoverRecord{Run: run, Source: sha, AttemptRun: run, AttemptSource: sha, Phase: "stop-verified",
		Witness: fleetDMMySQLCutoverSource{Original: original, Stage: stage, MySQLIdentity: strings.Repeat("c", 64),
			Journal: benchmarkResource{Name: fleetDMStageRecordName, Namespace: fleetDMCutoverJournalNamespace,
				UID: "10000000-0000-0000-0000-000000000010"}},
		ShutdownRequested: requested.Format(time.RFC3339Nano),
		ShutdownVerified:  requested.Add(3 * time.Second).Format(time.RFC3339Nano),
	}
	journal, err := record.object()
	if err != nil {
		t.Fatal(err)
	}
	valueObject(journal, "metadata")["uid"] = "10000000-0000-0000-0000-000000000022"
	valueObject(journal, "metadata")["resourceVersion"] = "28"
	for _, mode := range []string{"exact exit", "reported exit after attestation"} {
		t.Run(mode, func(t *testing.T) {
			metadata := valueObject(pod, "metadata")
			metadata["resourceVersion"] = "27"
			metadata["finalizers"] = []any{"external.test/protection", fleetDMShutdownFinalizer}
			metadata["annotations"] = object{fleetDMPauseOwner: run + ":" + sha}
			if mode != "exact exit" {
				valueObject(status, "state", "terminated")["finishedAt"] = requested.Add(4 * time.Second).Format(time.RFC3339Nano)
			}
			var patches int
			client := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if program == "git" {
					return []byte(sha + "\trefs/heads/main\n"), nil
				}
				if program != "kubectl" || len(args) < 3 {
					t.Fatalf("unexpected command: %s %v", program, args)
				}
				switch args[2] {
				case "get":
					if patches == 1 {
						return nil, nil
					}
					return json.Marshal(pod)
				case "patch":
					var edits []object
					if json.Unmarshal(data, &edits) != nil || len(edits) != 6 ||
						value(edits[0], "value") != original.Pod.UID || value(edits[1], "value") != "27" {
						t.Fatalf("unbound original Pod patch: %s", data)
					}
					remaining, _ := value(edits[4], "value").([]any)
					if len(remaining) != 1 || remaining[0] != "external.test/protection" {
						t.Fatalf("patch removed another finalizer: %s", data)
					}
					patches++
					return nil, nil
				default:
					t.Fatalf("journal replay requested volatile logs or an unplanned write: %v", args)
					return nil, nil
				}
			}}
			err := client.verifyFleetDMCutoverStop(t.Context(), journal, time.Now, nil)
			if mode == "exact exit" && (err != nil || patches != 1) {
				t.Fatalf("proved shutdown did not release its hold: %v, patches=%d", err, patches)
			}
			if mode != "exact exit" && (err == nil || patches != 0) {
				t.Fatalf("exit changed after its recorded attestation: %v, patches=%d", err, patches)
			}
		})
	}
}
