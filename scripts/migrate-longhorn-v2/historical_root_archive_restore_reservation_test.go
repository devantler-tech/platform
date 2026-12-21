package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestHistoricalRootRestoreReservationRecoversOnlyAnUnusedAttempt(t *testing.T) {
	const oldRun, newRun = "9911", "9912"
	oldSource, newSource := strings.Repeat("c", 40), strings.Repeat("d", 40)
	oldNamespace := historicalRootRestorePrefix + oldRun
	archive := historicalRootRestoreFixture(t)
	scope := archive.Destination.Assets.scope()
	archive.Record = benchmarkResource{Name: "historical-root-offsite-5678", Namespace: scope, UID: rustFSFixtureUID(25)}

	for _, trial := range []struct {
		name        string
		priorStatus string
		conclusion  string
		footprint   string
		lostAck     bool
		wantDelete  bool
		wantCreate  bool
	}{
		{name: "lost creation response", lostAck: true, wantCreate: true},
		{name: "unused reservation from a cancelled run", priorStatus: "completed", conclusion: "cancelled", wantDelete: true, wantCreate: true},
		{name: "active owner", priorStatus: "in_progress"},
		{name: "successful prior replay", priorStatus: "completed", conclusion: "success"},
		{name: "existing namespace", priorStatus: "completed", conclusion: "failure", footprint: "namespace"},
		{name: "existing verification receipt", priorStatus: "completed", conclusion: "failure", footprint: "receipt"},
		{name: "retained persistent volume", priorStatus: "completed", conclusion: "failure", footprint: "persistentvolumes"},
		{name: "retained Velero transfer", priorStatus: "completed", conclusion: "failure", footprint: "podvolumerestores.velero.io"},
	} {
		t.Run(trial.name, func(t *testing.T) {
			// A terminal workflow is necessary but does not establish that it
			// stopped before creating replay resources.
			var intent object
			if trial.priorStatus != "" {
				intent = historicalRootRestoreIntent(archive, oldRun, oldSource)
				valueObject(intent, "metadata")["uid"] = rustFSFixtureUID(26)
				valueObject(intent, "metadata")["resourceVersion"] = "51"
			}
			deletions, creations := 0, 0
			c := client{context: "admin@prod", run: func(_ context.Context, payload []byte, program string, args ...string) ([]byte, error) {
				switch program {
				case "gh":
					switch args[1] {
					case "repos/devantler-tech/platform/actions/runs/" + oldRun:
						return json.Marshal(finishedMigrationRun{
							ID: 9911, Status: trial.priorStatus, Conclusion: trial.conclusion,
							Branch: "main", Event: "workflow_dispatch", Attempt: 1, Source: oldSource, Path: historicalRootArchiveWorkflow,
						})
					case "repos/devantler-tech/platform/commits/" + oldSource:
						return json.Marshal(object{"sha": oldSource, "commit": object{"verification": object{"verified": true, "reason": "valid"}}})
					default:
						t.Fatalf("unexpected GitHub request %v", args)
					}
				case "git":
					switch args[0] {
					case "rev-list":
						return []byte(newSource + "\n" + oldSource + "\n"), nil
					case "diff":
						return nil, nil
					case "ls-remote":
						return []byte(newSource + "\trefs/heads/main\n"), nil
					}
				case "kubectl":
					switch args[2] {
					case "get":
						switch args[4] {
						case historicalRootRestoreIntentName:
							if intent != nil {
								return json.Marshal(intent)
							}
							return nil, nil
						case "--output=json":
							items := []object{}
							if args[3] == trial.footprint {
								switch trial.footprint {
								case "persistentvolumes":
									items = append(items, rustFSObject("v1", "PersistentVolume", "", "pvc-fixture", 28,
										object{"claimRef": object{"namespace": oldNamespace}}, nil))
								case "podvolumerestores.velero.io":
									items = append(items, rustFSObject("velero.io/v1", "PodVolumeRestore", "velero", "restore-fixture", 28,
										object{"pod": object{"namespace": oldNamespace}}, nil))
								}
							}
							return json.Marshal(object{"items": items})
						case oldNamespace:
							if args[3] == "namespace" && trial.footprint == "namespace" {
								return json.Marshal(rustFSObject("v1", "Namespace", "", oldNamespace, 29, nil, nil))
							}
						case "historical-root-restored-" + oldRun:
							if args[3] == "configmap" && trial.footprint == "receipt" {
								return json.Marshal(rustFSObject("v1", "ConfigMap", scope, args[4], 29, nil, nil))
							}
						}
						return nil, nil
					case "delete":
						var options object
						path := "--raw=/api/v1/namespaces/" + scope + "/configmaps/" + historicalRootRestoreIntentName
						if args[3] != path || json.Unmarshal(payload, &options) != nil ||
							text(options, "preconditions", "uid") != rustFSFixtureUID(26) ||
							text(options, "preconditions", "resourceVersion") != "51" {
							t.Fatalf("unbound reservation deletion: %v", args)
						}
						deletions++
						intent = nil
						return nil, nil
					case "create":
						if intent != nil || json.Unmarshal(payload, &intent) != nil ||
							text(intent, "data", "workflow-run") != newRun || text(intent, "data", "restore-namespace") != historicalRootRestorePrefix+newRun {
							t.Fatal("the new reservation was not bound to the exact run")
						}
						creations++
						valueObject(intent, "metadata")["uid"] = rustFSFixtureUID(27)
						valueObject(intent, "metadata")["resourceVersion"] = "52"
						if trial.lostAck {
							return nil, errors.New("creation response disappeared")
						}
						return json.Marshal(intent)
					}
				}
				t.Fatalf("unexpected restore reservation request %s %v", program, args)
				return nil, nil
			}}
			id, err := reserveHistoricalRootRestore(t.Context(), c, archive, historicalRootRestorePrefix+newRun, newRun, newSource)
			if (deletions == 1) != trial.wantDelete || (creations == 1) != trial.wantCreate {
				t.Fatalf("wrong reservation changes: deletes=%d creates=%d err=%v", deletions, creations, err)
			}
			if trial.wantCreate {
				if err != nil || id.UID != rustFSFixtureUID(27) {
					t.Fatalf("the replacement reservation was not proven: %v", err)
				}
			} else if err == nil || id != (benchmarkResource{}) {
				t.Fatal("the prior reservation was released without proof")
			}
		})
	}
}
