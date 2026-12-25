package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestFleetDMResumesAnInterruptedAssetCreationOnlyAfterTerminalOwnership(t *testing.T) {
	const resourceUID = "10000000-0000-0000-0000-000000000022"
	for _, trial := range []struct {
		name, phase, asset, actual, status string
		restore, valid                     bool
	}{
		{"resume a created copy policy", "copy-requested", "policy", "owned", "completed", false, true},
		{"original recovery can account for a created copy policy", "copy-requested", "policy", "owned", "completed", true, true},
		{"original recovery clears a missing pending copy policy", "copy-requested", "policy", "", "completed", true, true},
		{"forward retry keeps a missing asset pending for creation", "copy-requested", "policy", "", "completed", false, true},
		{"resume a created rebind admission binding", "rebind-requested", "binding", "owned", "completed", false, true},
		{"original recovery clears a missing rebind binding", "rebind-requested", "binding", "", "completed", true, true},
		{"reject foreign owner", "copy-requested", "policy", "foreign", "completed", true, false},
		{"reject changed spec", "rebind-requested", "binding", "changed", "completed", false, false},
		{"reject active previous owner", "copy-requested", "policy", "owned", "in_progress", false, false},
	} {
		t.Run(trial.name, func(t *testing.T) {
			record, desired := fleetDMPendingRecoveryFixture(t, trial.phase, trial.asset)
			var asset object
			if trial.actual != "" {
				asset = desired
				valueObject(asset, "metadata")["uid"] = resourceUID
				valueObject(asset, "metadata")["resourceVersion"] = "51"
			}
			switch trial.actual {
			case "foreign":
				valueObject(asset, "metadata", "annotations")[fleetDMCopyOwner] = "foreign"
			case "changed":
				valueObject(asset, "spec")["validationActions"] = []any{"Warn"}
			}
			observed, err := record.object()
			if err != nil {
				t.Fatal(err)
			}
			valueObject(observed, "metadata")["uid"] = "10000000-0000-0000-0000-000000000013"
			valueObject(observed, "metadata")["resourceVersion"] = "15"
			const retry = "7100003"
			source := strings.Repeat("b", 40)
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				switch program {
				case "gh":
					if len(args) != 2 || args[1] != "repos/devantler-tech/platform/actions/runs/"+record.Run {
						t.Fatal("retry checked a different previous workflow")
					}
					return json.Marshal(finishedMigrationRun{ID: 7100002, Status: trial.status, Conclusion: "cancelled",
						Source: record.Source, Branch: "main", Event: "workflow_dispatch", Attempt: 1,
						Path: ".github/workflows/prepare-longhorn-v2-node.yaml"})
				case "git":
					return []byte(source + "\trefs/heads/main\n"), nil
				case "kubectl":
					switch args[2] {
					case "auth":
						return []byte(`{"status":{"userInfo":{"username":"exact-workflow-user"}}}`), nil
					case "get":
						if args[3] == "configmap" && args[4] == fleetDMCutoverJournalName {
							return json.Marshal(observed)
						}
						if args[4] != text(desired, "metadata", "name") {
							t.Fatalf("unexpected asset read: %s", args[4])
						}
						if asset == nil {
							return nil, nil
						}
						return json.Marshal(asset)
					case "patch":
						if args[3] != "configmap" || args[4] != fleetDMCutoverJournalName {
							t.Fatal("retry mutated something other than its checkpoint")
						}
						var patch []object
						if json.Unmarshal(data, &patch) != nil || len(patch) != 4 ||
							text(patch[2], "path") != "/data/record" || text(patch[2], "value") != text(observed, "data", "record") ||
							text(patch[3], "path") != "/data/record" {
							t.Fatal("retry lost the exact journal CAS guard")
						}
						valueObject(observed, "data")["record"] = text(patch[3], "value")
						return []byte("{}"), nil
					}
				}
				return nil, fmt.Errorf("unexpected command: %s %v", program, args)
			}}
			err = c.resumeFleetDMCutover(t.Context(), observed, retry, source, "", record.Run, trial.restore)
			actual, readErr := readFleetDMCutoverRecord(observed)
			if (err == nil) != trial.valid || readErr != nil {
				t.Fatalf("unexpected resume result: %v, checkpoint read: %v", err, readErr)
			}
			if !trial.valid {
				if actual != record {
					t.Fatal("failed ownership checks changed the checkpoint")
				}
				return
			}
			if actual.AttemptRun != retry || actual.AttemptSource != source || actual.Phase != record.Phase || actual.Witness != record.Witness {
				t.Fatal("retry changed the stopped workload or source/destination identities")
			}
			if trial.actual == "owned" {
				owned := actual.Copy.Policy
				if trial.phase == "rebind-requested" {
					owned = actual.Rebind.Binding
				}
				if owned.UID != resourceUID || actual.Copy.Pending != "" || actual.Rebind.Pending != "" {
					t.Fatal("retry did not checkpoint the exact existing asset")
				}
			} else if trial.restore {
				if actual.Copy.Pending != "" || actual.Rebind.Pending != "" || actual.Recovery != fleetDMOriginalRecoveryRequested {
					t.Fatal("original recovery did not close the absent asset intent without creating it")
				}
			} else if actual.Copy.Pending != trial.asset {
				t.Fatal("forward recovery lost the unfulfilled creation intent")
			}
		})
	}
}

func fleetDMPendingRecoveryFixture(t *testing.T, phase, key string) (fleetDMCutoverRecord, object) {
	t.Helper()
	stage, original := fleetDMStageCutoverFixture()
	original.StartedAt = "2026-12-03T20:00:00Z"
	record := fleetDMCutoverRecord{
		Run: "7100002", Source: strings.Repeat("a", 40), AttemptRun: "7100002", AttemptSource: strings.Repeat("a", 40),
		Phase: phase, ShutdownRequested: "2026-12-03T21:00:00Z", ShutdownVerified: "2026-12-03T21:00:02Z",
		Witness: fleetDMMySQLCutoverSource{Original: original, Stage: stage, MySQLIdentity: strings.Repeat("c", 64),
			Journal: benchmarkResource{Name: fleetDMStageRecordName, Namespace: fleetDMCutoverJournalNamespace,
				UID: "10000000-0000-0000-0000-000000000010"}},
		Copy: fleetDMCopyCheckpoint{Executor: "exact-workflow-user"},
	}
	if phase == "copy-requested" {
		record.Copy.Pending = key
		_, _, desired, err := fleetDMCopyAsset(record, key)
		if err != nil {
			t.Fatal(err)
		}
		return record, desired
	}
	owner := record.Run + ":" + record.Source
	copyName, rebindName := "lh-fleetdm-copy-"+record.Run, "lh-fleetdm-claim-"+record.Run
	record.Copy.Policy = benchmarkResource{Name: copyName, UID: "10000000-0000-0000-0000-000000000030"}
	record.Copy.Binding = benchmarkResource{Name: copyName, UID: "10000000-0000-0000-0000-000000000031"}
	record.Copy.Isolation = benchmarkResource{Name: fleetDMCopyIsolation.Prefix + record.Run, Namespace: fleetDMNamespace,
		UID: "10000000-0000-0000-0000-000000000032"}
	record.Copy.Gate = benchmarkResource{Name: fleetDMCopyGate + record.Run, Namespace: fleetDMNamespace,
		UID: "10000000-0000-0000-0000-000000000033"}
	record.Copy.Pod = benchmarkResource{Name: fleetDMCopyPodStem + record.Run, Namespace: fleetDMNamespace,
		UID: "10000000-0000-0000-0000-000000000034"}
	record.Rebind.Policy = benchmarkResource{Name: rebindName, UID: "10000000-0000-0000-0000-000000000035"}
	record.Rebind.Pending = key
	binding := benchmarkDenyBinding(rebindName, record.Rebind.Policy.UID)
	valueObject(binding, "metadata")["annotations"] = object{fleetDMCopyOwner: owner}
	return record, binding
}

func TestFleetDMPendingCopyResourcesRejectDifferentBehavior(t *testing.T) {
	record, _ := fleetDMPendingRecoveryFixture(t, "copy-requested", "policy")
	for _, trial := range []struct {
		key    string
		change func(object)
	}{
		{"isolation", func(asset object) { delete(valueObject(asset, "spec"), "egressDeny") }},
		{"gate", func(asset object) { valueObject(asset, "data")["state"] = "run" }},
		{"pod", func(asset object) {
			valueObject(asset, "spec")["nodeSelector"] = object{"kubernetes.io/hostname": "wrong-worker"}
		}},
	} {
		t.Run(trial.key, func(t *testing.T) {
			_, namespace, desired, err := fleetDMCopyAsset(record, trial.key)
			if err != nil {
				t.Fatal(err)
			}
			encoded, err := json.Marshal(desired)
			if err != nil {
				t.Fatal(err)
			}
			var actual object
			if err := json.Unmarshal(encoded, &actual); err != nil {
				t.Fatal(err)
			}
			valueObject(actual, "metadata")["uid"] = "10000000-0000-0000-0000-000000000022"
			valueObject(actual, "metadata")["resourceVersion"] = "51"
			c := client{}
			if err := c.proveFleetDMPendingAsset(t.Context(), record, namespace, actual, desired); err != nil {
				t.Fatalf("the exact native resource was refused: %v", err)
			}
			trial.change(actual)
			if err := c.proveFleetDMPendingAsset(t.Context(), record, namespace, actual, desired); err == nil {
				t.Fatal("retry accepted a resource with different behavior")
			}
		})
	}
}
