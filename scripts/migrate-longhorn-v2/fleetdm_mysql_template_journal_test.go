package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestFleetDMTemplateAdoptionUsesTheCompletedWorkflowDispatchRevision(t *testing.T) {
	record, _ := fleetDMPendingRecoveryFixture(t, "cutover-completed", "")
	record.AttemptRun = "7100004"
	record.AttemptSource = strings.Repeat("b", 40)
	record.Rebind.Binding = benchmarkResource{Name: record.Rebind.Policy.Name, UID: "10000000-0000-0000-0000-000000000036"}
	record.Rebind.Claim = benchmarkResource{Name: fleetDMMySQLClaim, Namespace: fleetDMNamespace, UID: "10000000-0000-0000-0000-000000000037"}
	currentMain := strings.Repeat("c", 40)
	dispatch := strings.Repeat("d", 40)
	servingRead := errors.New("stop at the first serving-state read")

	for _, trial := range []struct {
		name, dispatchSource, runSource string
		admitted                        bool
	}{
		{"ordinary cutover", "", record.AttemptSource, true},
		{"rebound cutover", dispatch, dispatch, true},
		{"wrong dispatch revision", dispatch, record.AttemptSource, false},
	} {
		t.Run(trial.name, func(t *testing.T) {
			cutover := record
			cutover.AttemptDispatchSource = trial.dispatchSource
			if !cutover.valid() {
				t.Fatal("fixture must be a completed and owner-bound cutover")
			}
			c := client{
				context: "admin@prod",
				readProviderVolume: func(context.Context, string) (object, error) {
					t.Fatal("provider inspection came before serving-state verification")
					return nil, nil
				},
				run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
					if data != nil {
						t.Fatalf("unexpected input before adoption qualification: %s %v", program, args)
					}
					switch {
					case program == "git" && slices.Equal(args, []string{"ls-remote", "--exit-code", "https://github.com/devantler-tech/platform.git", "refs/heads/main"}):
						return []byte(currentMain + "\trefs/heads/main\n"), nil
					case program == "gh" && slices.Equal(args, []string{"api", "repos/devantler-tech/platform/actions/runs/7100004"}):
						return json.Marshal(finishedMigrationRun{
							ID: 7100004, Status: "completed", Conclusion: "success",
							Source: trial.runSource, Branch: "main", Event: "workflow_dispatch", Attempt: 1,
							Path: ".github/workflows/prepare-longhorn-v2-node.yaml",
						})
					case program == "kubectl" && slices.Contains(args, "get") && slices.Contains(args, fleetDMMySQLController):
						return nil, servingRead
					default:
						t.Fatalf("unexpected command before adoption qualification: %s %v", program, args)
						return nil, nil
					}
				},
			}
			_, err := qualifyFleetDMTemplatePlan(t.Context(), c, cutover, "7100005", currentMain, nil)
			if errors.Is(err, servingRead) != trial.admitted || err == nil {
				t.Fatalf("serving-state admission=%t, want %t (error: %v)", errors.Is(err, servingRead), trial.admitted, err)
			}
		})
	}
}

func TestFleetDMTemplateAuthorizationRequiresTheProtectedMainWorkflowAndOneRun(t *testing.T) {
	for _, trial := range []struct {
		name, operation, confirmation, ref, database string
		pass                                         bool
	}{
		{"initial", fleetDMTemplateAdoptOperation, fleetDMTemplateAdoptOperation + ":72001", "refs/heads/main", "", true},
		{"resume", fleetDMTemplateResumeOperation, fleetDMTemplateResumeOperation + ":72002", "refs/heads/main", "", true},
		{"different operation", fleetDMTemplateAdoptOperation, fleetDMTemplateResumeOperation + ":72001", "refs/heads/main", "", false},
		{"foreign branch", fleetDMTemplateAdoptOperation, fleetDMTemplateAdoptOperation + ":72001", "refs/heads/feature", "", false},
		{"second run", fleetDMTemplateAdoptOperation, fleetDMTemplateAdoptOperation + ":72001:72002", "refs/heads/main", "", false},
		{"database selector", fleetDMTemplateAdoptOperation, fleetDMTemplateAdoptOperation + ":72001", "refs/heads/main", "other", false},
	} {
		t.Run(trial.name, func(t *testing.T) {
			env := map[string]string{
				"GITHUB_ACTIONS": "true", "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REF": trial.ref,
				"GITHUB_REPOSITORY": "devantler-tech/platform", "GITHUB_RUN_ATTEMPT": "1", "RUNNER_ENVIRONMENT": "github-hosted",
				"GITHUB_WORKFLOW_REF": "devantler-tech/platform/.github/workflows/prepare-longhorn-v2-node.yaml@refs/heads/main",
				"GITHUB_SHA":          strings.Repeat("c", 40), "GITHUB_RUN_ID": "72003",
				"LONGHORN_V2_CONFIRM": trial.confirmation, "LONGHORN_V2_OPERATION": trial.operation, "LONGHORN_V2_DATABASE": trial.database,
			}
			bound, err := authorizeFleetDMTemplateAdoption(func(key string) string { return env[key] }, trial.operation)
			if (err == nil) != trial.pass || trial.pass && trial.operation+":"+bound != trial.confirmation {
				t.Fatalf("unexpected template adoption authorization: %v", err)
			}
		})
	}
}

func TestFleetDMTemplateJournalKeepsServingAndStorageIdentityAcrossTheOrphanWindow(t *testing.T) {
	record := fleetDMTemplateJournalFixture(t)
	cm, err := record.object()
	if err != nil {
		t.Fatal(err)
	}
	valueObject(cm, "metadata")["uid"] = "94ebec25-77de-4a46-8b10-a06a258ff6c0"
	valueObject(cm, "metadata")["resourceVersion"] = "27"
	if got, err := readFleetDMTemplateAdoptionRecord(cm); err != nil || got != record {
		t.Fatalf("the exact plan must round-trip: %v", err)
	}
	pause := record
	pause.Phase = "pause-requested"
	pending := pause
	pending.Phase = "orphan-requested"
	if !record.accepts(pause) || !pause.accepts(pending) || record.accepts(pending) {
		t.Fatal("the pause intent must precede the orphan intent")
	}
	orphaned := pending
	orphaned.Phase = "recreate-requested"
	if !pending.accepts(orphaned) || record.accepts(orphaned) {
		t.Fatal("the orphan intent must precede the recreation intent")
	}
	created := orphaned
	created.Phase = "controller-created"
	created.Replacement = benchmarkResource{Name: fleetDMMySQLController, Namespace: fleetDMNamespace,
		UID: "94ebec25-77de-4a46-8b10-a06a258ff6c1"}
	if !orphaned.accepts(created) {
		t.Fatal("the journal must bind the replacement UID after recreation")
	}
	for _, drift := range []string{"changed claim", "changed pod", "missing revision", "original controller", "stale source"} {
		t.Run(drift, func(t *testing.T) {
			next := created
			switch drift {
			case "changed claim":
				next.Claim.UID = "94ebec25-77de-4a46-8b10-a06a258ff6c2"
			case "changed pod":
				next.Serving.Pod.UID = "94ebec25-77de-4a46-8b10-a06a258ff6c2"
			case "missing revision":
				next.Revision = benchmarkResource{}
			case "original controller":
				next.Replacement = record.Serving.Controller
			case "stale source":
				next.Source = strings.Repeat("c", 40)
			}
			if orphaned.accepts(next) {
				t.Fatal("the durable checkpoint accepted drift")
			}
		})
	}
}

func fleetDMTemplateJournalFixture(t *testing.T) fleetDMTemplateAdoptionRecord {
	t.Helper()
	const uid = "94ebec25-77de-4a46-8b10-a06a258ff6"
	source, run := strings.Repeat("a", 40), "7100001"
	serving := fleetDMServingV2{
		Controller: benchmarkResource{Name: fleetDMMySQLController, Namespace: fleetDMNamespace, UID: uid + "af"},
		Pod:        benchmarkResource{Name: fleetDMMySQLPod, Namespace: fleetDMNamespace, UID: uid + "ab"},
		Node:       "prod-worker-1", Revision: "current-mysql",
		Process: "containerd://" + strings.Repeat("e", 64), StartedAt: "2026-01-02T03:04:05Z",
	}
	sts := fleetDMTemplateAdoptionFixture(serving.Controller)
	desired, err := fleetDMV2ControllerReplacement(sts, serving.Controller, run, source)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(desired)
	if err != nil {
		t.Fatal(err)
	}
	strategy, err := json.Marshal(value(sts, "spec", "updateStrategy"))
	if err != nil {
		t.Fatal(err)
	}
	return fleetDMTemplateAdoptionRecord{Run: run, Source: source, AttemptRun: run, AttemptSource: source,
		Phase: "prepared", CutoverRun: "7100000", CutoverSource: strings.Repeat("b", 40),
		MySQLIdentity:  strings.Repeat("c", 64),
		Serving:        serving,
		Release:        benchmarkResource{Name: fleetDMNamespace, Namespace: fleetDMNamespace, UID: uid + "ac"},
		Claim:          benchmarkResource{Name: fleetDMMySQLClaim, Namespace: fleetDMNamespace, UID: uid + "ad"},
		Revision:       benchmarkResource{Name: serving.Revision, Namespace: fleetDMNamespace, UID: uid + "ae"},
		PV:             benchmarkResource{Name: "fleet-v2", UID: uid + "a8"},
		Volume:         benchmarkResource{Name: "fleet-v2", Namespace: "longhorn-system", UID: uid + "a9"},
		ControllerJSON: string(raw), StrategyJSON: string(strategy)}
}

func TestFleetDMTemplateCheckpointAcceptsOnlyAnExactReadbackAfterAnUncertainWrite(t *testing.T) {
	record := fleetDMTemplateJournalFixture(t)
	next := record
	next.Phase = "pause-requested"
	const uid, foreignUID = "94ebec25-77de-4a46-8b10-a06a258ff6c0", "94ebec25-77de-4a46-8b10-a06a258ff6c9"
	original, err := record.object()
	if err != nil {
		t.Fatal(err)
	}
	valueObject(original, "metadata")["uid"], valueObject(original, "metadata")["resourceVersion"] = uid, "27"
	for _, trial := range []struct {
		name string
		got  fleetDMTemplateAdoptionRecord
		uid  string
		pass bool
	}{
		{"exact record committed", next, uid, true},
		{"write did not commit", record, uid, false},
		{"same name but different object", next, foreignUID, false},
	} {
		t.Run(trial.name, func(t *testing.T) {
			seen, err := trial.got.object()
			if err != nil {
				t.Fatal(err)
			}
			valueObject(seen, "metadata")["uid"], valueObject(seen, "metadata")["resourceVersion"] = trial.uid, "28"
			writes := 0
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				switch {
				case program == "git" && len(args) > 0 && args[0] == "ls-remote":
					return []byte(next.AttemptSource + "\trefs/heads/main\n"), nil
				case program == "kubectl" && len(args) > 2 && args[2] == "patch":
					var changes []object
					if json.Unmarshal(data, &changes) != nil || len(changes) != 4 ||
						text(changes[0], "value") != uid || text(changes[1], "value") != "27" ||
						text(changes[2], "path") != "/data/record" || text(changes[2], "op") != "test" ||
						text(changes[2], "value") != text(original, "data", "record") {
						t.Fatal("the checkpoint write omitted the exact identity and prior data preconditions")
					}
					writes++
					return nil, errors.New("the write response was lost")
				case program == "kubectl" && len(args) > 2 && args[2] == "get":
					return json.Marshal(seen)
				default:
					t.Fatal("an unexpected command was executed")
					return nil, nil
				}
			}}
			err = c.advanceFleetDMTemplateAdoption(t.Context(), original, next)
			if (err == nil) != trial.pass || writes != 1 {
				t.Fatalf("unexpected checkpoint result: %v, writes: %d", err, writes)
			}
		})
	}
}

func TestFleetDMTemplateResumeRevalidatesFailedTerminalCheckpoint(t *testing.T) {
	record := fleetDMTemplateJournalFixture(t)
	record.Phase = "template-active"
	record.Replacement = record.Serving.Controller
	record.Replacement.UID = "94ebec25-77de-4a46-8b10-a06a258ff6c0"
	cutover := fleetDMCutoverRecord{AttemptRun: record.CutoverRun, AttemptSource: record.CutoverSource}
	cutover.Witness.MySQLIdentity = record.MySQLIdentity
	cutover.Witness.Original.HelmRelease = record.Release
	cutover.Witness.Original.Controller = record.Serving.Controller
	cutover.Witness.Stage.PV, cutover.Witness.Stage.Volume = record.PV, record.Volume
	cutover.Rebind.Claim = record.Claim
	next := record
	next.AttemptRun, next.AttemptSource = "7100002", strings.Repeat("d", 40)
	journal, err := record.object()
	if err != nil {
		t.Fatal(err)
	}
	meta := valueObject(journal, "metadata")
	meta["uid"], meta["resourceVersion"] = "94ebec25-77de-4a46-8b10-a06a258ff6c1", "27"
	for _, trial := range []struct {
		name, conclusion, workflow string
		verifyErr                  error
		wantProof, wantWrite       bool
	}{
		{"failed with exact live template", "failure", ".github/workflows/prepare-longhorn-v2-node.yaml", nil, true, true},
		{"failed with changed live template", "failure", ".github/workflows/prepare-longhorn-v2-node.yaml", errFleetDMTemplateAdoption, true, false},
		{"successful attempt already owns the proof", "success", ".github/workflows/prepare-longhorn-v2-node.yaml", nil, false, false},
		{"different protected workflow", "failure", ".github/workflows/prepare-longhorn-v2-benchmark.yaml", nil, false, false},
	} {
		t.Run(trial.name, func(t *testing.T) {
			parsed, err := record.object()
			if err != nil {
				t.Fatal(err)
			}
			valueObject(parsed, "metadata")["uid"], valueObject(parsed, "metadata")["resourceVersion"] = meta["uid"], "28"
			proved, wrote := false, false
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				switch {
				case program == "gh" && slices.Equal(args, []string{"api", "repos/devantler-tech/platform/actions/runs/" + record.Run}):
					return json.Marshal(finishedMigrationRun{ID: 7100001, Status: "completed", Conclusion: trial.conclusion,
						Source: record.Source, Branch: "main", Event: "workflow_dispatch", Attempt: 1, Path: trial.workflow})
				case program == "git" && len(args) > 0 && args[0] == "ls-remote":
					return []byte(next.AttemptSource + "\trefs/heads/main\n"), nil
				case program == "kubectl" && len(args) > 2 && args[2] == "get":
					if wrote {
						return json.Marshal(parsed)
					}
					return json.Marshal(journal)
				case program == "kubectl" && len(args) > 2 && args[2] == "patch":
					var changes []object
					if !proved || json.Unmarshal(data, &changes) != nil || len(changes) != 4 ||
						text(changes[0], "value") != meta["uid"] || text(changes[1], "value") != "27" ||
						text(changes[2], "path") != "/data/record" || text(changes[2], "op") != "test" ||
						text(changes[2], "value") != text(journal, "data", "record") ||
						text(changes[3], "path") != "/data/record" || text(changes[3], "op") != "replace" {
						t.Fatal("terminal recovery attempted an unverified journal change")
					}
					var checkpoint fleetDMTemplateAdoptionRecord
					if err := json.Unmarshal([]byte(text(changes[3], "value")), &checkpoint); err != nil || checkpoint != next {
						t.Fatal("terminal recovery modified more than the attempt identity")
					}
					valueObject(parsed, "data")["record"] = text(changes[3], "value")
					wrote = true
					return nil, nil
				default:
					t.Fatalf("unexpected command: %s %v", program, args)
					return nil, nil
				}
			}}
			err = c.resumeFleetDMTemplateAdoption(t.Context(), cutover, next.AttemptRun, next.AttemptSource, record.Run,
				func(_ context.Context, got fleetDMTemplateAdoptionRecord) error {
					if got != record || wrote {
						t.Fatal("terminal recovery did not prove the exact existing journal before any write")
					}
					proved = true
					return trial.verifyErr
				})
			if (err == nil) != trial.wantWrite || proved != trial.wantProof || wrote != trial.wantWrite {
				t.Fatalf("resume: %v, proof attempted: %t, journal written: %t", err, proved, wrote)
			}
		})
	}
}
