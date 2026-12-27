package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestCNPGNameRecoveryCarriesOnlyItsAuthorizedDatabaseScope(t *testing.T) {
	fixture := cnpgStreamingStandbyStageFixture(t)
	good := cnpgSource{Namespace: "ate-system", Name: "substrate-db"}
	primary := benchmarkIdentity(cnpgRecoveryPodByName(fixture.Pods, "substrate-db-1"))
	spare := benchmarkIdentity(cnpgRecoveryPodByName(fixture.Pods, "substrate-db-3"))
	if primary.UID == "" || spare.UID == "" {
		t.Fatal("the fixture must contain the surviving writer and standby")
	}
	for _, trial := range []struct {
		name    string
		auth    cnpgSource
		allowed bool
	}{
		{name: "exact database", auth: good, allowed: true},
		{name: "default scope"},
		{name: "other database", auth: cnpgSource{Namespace: "kagent", Name: "kagent-db"}},
	} {
		t.Run(trial.name, func(t *testing.T) {
			c := client{context: "admin@prod", cnpgStreamingCutover: trial.auth,
				run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
					if data != nil || program != "kubectl" || len(args) < 4 || args[2] != "get" {
						t.Fatalf("unexpected command in name-recovery observation: %s %v", program, args)
					}
					switch args[3] {
					case "clusters.postgresql.cnpg.io":
						return json.Marshal(fixture.Cluster)
					case "pod":
						return json.Marshal(cnpgRecoveryPodByName(fixture.Pods, args[4]))
					case "pods":
						return json.Marshal(object{"items": []object{cnpgRecoveryPodByName(fixture.Pods, primary.Name), cnpgRecoveryPodByName(fixture.Pods, spare.Name)}})
					default:
						t.Fatalf("unexpected native resource: %s", args[3])
						return nil, nil
					}
				}}
			journal := umamiStandbyReplacementJournal{c: c, record: umamiStandbyReplacementRecord{
				Original: cnpgStandbyCutover{Database: benchmarkIdentity(fixture.Cluster)}, Primary: primary,
				OtherPods: map[string]benchmarkResource{primary.Name: primary, spare.Name: spare},
			}}
			observed, _, err := observeUmamiUnchangedPeers(t.Context(), &journal)
			if err != nil || observed.streamingCutover != trial.allowed || len(observed.Pods) != 2 {
				t.Fatalf("incorrect surviving-peer scope: authorized=%t peers=%d err=%v", observed.streamingCutover, len(observed.Pods), err)
			}
		})
	}
}

func TestCNPGStreamingRecoveryChecksTheWALForkAfterSwitchover(t *testing.T) {
	for _, trial := range []struct {
		name, timeline, history string
		qualified               bool
	}{
		{name: "original timeline", timeline: "3", qualified: true},
		{name: "verified fork", timeline: "4", history: "3\t0/8800000\tcontrolled switchover\n", qualified: true},
		{name: "fork before replayed WAL", timeline: "4", history: "3\t0/7000000\told fork\n"},
		{name: "unrelated WAL fork", timeline: "4", history: "2\t0/8800000\tother parent\n"},
	} {
		t.Run(trial.name, func(t *testing.T) {
			observation := cnpgStreamingStandbyStageFixture(t)
			name := text(observation.Cluster, "status", "currentPrimary")
			writer := cnpgRecoveryPodByName(observation.Pods, name)
			primary := postgresState{SystemID: "12345", Timeline: trial.timeline, FlushLSN: "0/9000000"}
			observation.States[name] = primary
			standby := postgresState{SystemID: "12345", Timeline: "3", InRecovery: true, ReplayLSN: "0/8000000"}
			queries := 0
			c := client{context: "admin@prod", run: func(_ context.Context, input []byte, program string, args ...string) ([]byte, error) {
				if input != nil || program != "kubectl" || len(args) < 4 || trial.timeline == standby.Timeline {
					t.Fatalf("unexpected operation during recovery lineage check: %s %v", program, args)
				}
				switch args[2] {
				case "get":
					return json.Marshal(writer)
				case "exec":
					if args[3] != name || !slices.Contains(args, "--command="+umamiTimelineSQL) {
						t.Fatal("timeline verification escaped the exact writer and fixed SQL")
					}
					queries++
					return json.Marshal(object{"system_id": primary.SystemID, "timeline": primary.Timeline, "in_recovery": false, "history": trial.history})
				default:
					t.Fatalf("unexpected action: %s", args[2])
					return nil, nil
				}
			}}
			if err := verifyCNPGStreamingRecoveryLineage(t.Context(), c, observation, standby); (err == nil) != trial.qualified || (queries == 1) != (trial.timeline != standby.Timeline) {
				t.Fatalf("unexpected recovery lineage result with %d SQL queries: %v", queries, err)
			}
		})
	}
}

func TestCNPGStreamingCutoverGrantsOnlyTheTwoVerifiedDatabases(t *testing.T) {
	for _, trial := range []struct {
		name, database, operation, original, spare, attempt string
		wanted                                              cnpgSource
	}{
		{name: "Substrate standby read", database: "substrate-db", operation: observeCNPGV1StandbyOperation, original: "substrate-db-2", spare: "substrate-db-3",
			attempt: "1", wanted: cnpgSource{Namespace: "ate-system", Name: "substrate-db"}},
		{name: "kagent primary switchover", database: "kagent-db", operation: switchCNPGPrimaryOperation, original: "kagent-db-1", spare: "kagent-db-3",
			attempt: "1", wanted: cnpgSource{Namespace: "kagent", Name: "kagent-db"}},
		{name: "foreign database", database: "umami-db", operation: replaceCNPGV1StandbyOperation, original: "umami-db-2", spare: "umami-db-3", attempt: "1"},
		{name: "interchanged spare", database: "kagent-db", operation: replaceCNPGV1StandbyOperation, original: "kagent-db-2", spare: "substrate-db-3", attempt: "1"},
		{name: "later Actions attempt", database: "kagent-db", operation: replaceCNPGV1StandbyOperation, original: "kagent-db-2", spare: "kagent-db-3", attempt: "2"},
	} {
		t.Run(trial.name, func(t *testing.T) {
			env := map[string]string{
				"GITHUB_ACTIONS": "true", "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REF": "refs/heads/main",
				"GITHUB_REPOSITORY": "devantler-tech/platform", "GITHUB_RUN_ATTEMPT": trial.attempt, "RUNNER_ENVIRONMENT": "github-hosted",
				"GITHUB_WORKFLOW_REF": "devantler-tech/platform/.github/workflows/prepare-longhorn-v2-node.yaml@refs/heads/main",
				"GITHUB_SHA":          strings.Repeat("a", 40), "GITHUB_RUN_ID": "49044444444",
				"LONGHORN_V2_OPERATION": trial.operation, "LONGHORN_V2_DATABASE": trial.database,
				"LONGHORN_V2_CONFIRM": trial.operation + ":" + trial.original + ":" + trial.spare,
			}
			grant, err := authorizeCNPGStreamingCutover(func(key string) string { return env[key] }, trial.operation)
			if grant.Database != trial.wanted || (err == nil) != (trial.wanted != (cnpgSource{})) {
				t.Fatalf("unexpected scope admission: %+v %v", grant.Database, err)
			}
		})
	}
}

func TestCNPGStreamingCutoverRequiresTheExactCompletedRecovery(t *testing.T) {
	const ns, name, run = "ate-system", "substrate-db", "49044444444"
	database := cnpgSource{Namespace: ns, Name: name}
	source := strings.Repeat("a", 40)
	primary := postgresState{SystemID: "12345", Timeline: "3", FlushLSN: "0/9000000"}
	cluster := benchmarkResource{Namespace: ns, Name: name, UID: "55000000-0000-0000-0000-000000000001"}
	sourcePV := benchmarkResource{Name: "pvc-55000000-0000-0000-0000-000000000002", UID: "55000000-0000-0000-0000-000000000003"}
	backup := benchmarkResource{Namespace: ns, Name: "lh-cnpg-stream-" + run + "-backup", UID: "55000000-0000-0000-0000-000000000006"}
	replay := benchmarkResource{Namespace: ns, Name: "lh-cnpg-stream-" + run + "-replay", UID: "55000000-0000-0000-0000-000000000009"}
	for _, trial := range []struct {
		name   string
		change func(*cnpgStreamingRecoveryRecord)
		want   bool
	}{
		{name: "completed recovery", want: true},
		{name: "completed rebound recovery", change: func(r *cnpgStreamingRecoveryRecord) { r.DispatchSource = strings.Repeat("b", 40) }, want: true},
		{name: "invalid rebound dispatch", change: func(r *cnpgStreamingRecoveryRecord) { r.DispatchSource = "main" }},
		{name: "redundant rebound dispatch", change: func(r *cnpgStreamingRecoveryRecord) { r.DispatchSource = r.Source }},
		{name: "unfinished replay", change: func(r *cnpgStreamingRecoveryRecord) { r.Phase = "replay-released" }},
		{name: "pending mutation", change: func(r *cnpgStreamingRecoveryRecord) { r.PendingResource = "replay" }},
		{name: "different database instance", change: func(r *cnpgStreamingRecoveryRecord) { r.Cluster.UID = r.Standby.UID }},
		{name: "different PostgreSQL system", change: func(r *cnpgStreamingRecoveryRecord) { r.Barrier.SystemID = "67890" }},
		{name: "later WAL than live primary", change: func(r *cnpgStreamingRecoveryRecord) { r.Barrier.ReplayLSN = "0/A000000" }},
		{name: "backup and replay share native volume", change: func(r *cnpgStreamingRecoveryRecord) {
			id := r.Resources["replay-longhorn"]
			id.UID = r.Resources["backup-longhorn"].UID
			r.Resources["replay-longhorn"] = id
		}},
		{name: "foreign journal asset", change: func(r *cnpgStreamingRecoveryRecord) { r.Resources["backup"] = r.Standby }},
	} {
		t.Run(trial.name, func(t *testing.T) {
			r := cnpgStreamingRecoveryRecord{Version: 1, Run: run, Source: source, Node: "prod-worker-1", Database: name, Phase: "verified-retained",
				Cluster: cluster, Standby: benchmarkResource{Namespace: ns, Name: name + "-3", UID: "55000000-0000-0000-0000-000000000004"},
				SourcePV: sourcePV, SourceLH: benchmarkResource{Namespace: "longhorn-system", Name: sourcePV.Name, UID: "55000000-0000-0000-0000-000000000005"},
				Barrier: postgresState{SystemID: "12345", Timeline: "3", InRecovery: true, ReplayLSN: "0/8000000"},
				Resources: map[string]benchmarkResource{
					"backup": backup, "backup-pv": {Name: "pvc-" + backup.UID, UID: "55000000-0000-0000-0000-000000000007"},
					"backup-longhorn": {Namespace: "longhorn-system", Name: "pvc-" + backup.UID, UID: "55000000-0000-0000-0000-000000000008"},
					"replay":          replay, "replay-pv": {Name: "pvc-" + replay.UID, UID: "55000000-0000-0000-0000-000000000010"},
					"replay-longhorn": {Namespace: "longhorn-system", Name: "pvc-" + replay.UID, UID: "55000000-0000-0000-0000-000000000011"},
				},
			}
			if trial.change != nil {
				trial.change(&r)
			}
			encoded, err := json.Marshal(r)
			if err != nil {
				t.Fatal(err)
			}
			cm := object{"apiVersion": "v1", "kind": "ConfigMap", "metadata": object{
				"name": "lh-cnpg-stream-" + name, "namespace": "longhorn-system",
				"uid": "55000000-0000-0000-0000-000000000012", "resourceVersion": "17",
				"annotations": object{cnpgStreamingRecoveryOwner: run + ":" + source},
			}, "data": object{"record": string(encoded)}}
			got, err := bindCNPGStreamingCutoverProof(cm, database, cluster, primary)
			if (err == nil) != trial.want || err == nil && (got.Run != run || got.Resources["backup"] != backup) {
				t.Fatalf("unexpected proof admission: %v", err)
			}
			if !trial.want {
				return
			}
			bound := captureCNPGStreamingRecovery(cm)
			if !validCNPGRecordedStreamingRecovery(database, &bound) ||
				!sameCNPGStreamingRecovery(&bound, &bound) {
				t.Fatal("the completed recovery was not bound to its journal")
			}
			missingBackup := errors.New("the recorded retained backup claim is absent")
			backupReads := 0
			c := client{context: "admin@prod", cnpgStreamingCutover: database,
				run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
					if data == nil && program == "gh" && slices.Equal(args, []string{"api", "repos/devantler-tech/platform/actions/runs/" + run + "/attempts/1"}) {
						return json.Marshal(object{"id": 49044444444, "status": "completed", "conclusion": "success",
							"head_sha": r.workflowSource(), "head_branch": "main", "event": "workflow_dispatch", "run_attempt": 1,
							"path": ".github/workflows/prepare-longhorn-v2-node.yaml"})
					}
					if data == nil && program == "kubectl" && len(args) >= 5 && args[2] == "get" {
						switch args[3] {
						case "configmap":
							return json.Marshal(cm)
						case "persistentvolumeclaim":
							if args[4] == backup.Name {
								backupReads++
								return nil, missingBackup
							}
						case "persistentvolume":
							if args[4] == "pvc-"+backup.UID {
								return []byte("{}"), nil
							}
						}
					}
					t.Fatalf("unexpected native proof read or a write: %s %v", program, args)
					return nil, nil
				}}
			observation := cnpgObservation{
				Cluster: object{"metadata": object{"name": name, "namespace": ns, "uid": cluster.UID},
					"status": object{"currentPrimary": name + "-1"}},
				States: map[string]postgresState{name + "-1": primary}, streamingCutover: true,
			}
			if trial.change == nil {
				t.Run("terminal promotion receipt", func(t *testing.T) {
					testCNPGPromotionArchiveReceipt(t, database, r, bound, cm, observation)
				})
			}
			if err := verifyRecordedCNPGStreamingRecovery(t.Context(), c, observation, database, &bound, nil); !errors.Is(err, missingBackup) || backupReads != 1 {
				t.Fatalf("terminal proof must read and reject the missing retained backup, got %v after %d reads", err, backupReads)
			}
			for _, change := range []func(){
				func() { valueObject(cm, "metadata")["uid"] = "55000000-0000-0000-0000-000000000013" },
				func() {
					valueObject(cm, "metadata")["uid"] = bound.Journal.UID
					replacement := r.Resources["replay-longhorn"]
					replacement.UID = "55000000-0000-0000-0000-000000000014"
					r.Resources["replay-longhorn"] = replacement
					replacementRecord, err := json.Marshal(r)
					if err != nil {
						t.Fatal(err)
					}
					valueObject(cm, "data")["record"] = string(replacementRecord)
				},
			} {
				change()
				if _, err := bindCNPGStreamingCutoverProof(cm, database, cluster, primary); err != nil {
					t.Fatalf("the independently valid replacement proof should pass its own validation: %v", err)
				}
				current := captureCNPGStreamingRecovery(cm)
				if sameCNPGStreamingRecovery(&bound, &current) {
					t.Fatal("an existing cutover accepted a replacement recovery binding")
				}
				if err := verifyRecordedCNPGStreamingRecovery(t.Context(), c, observation, database, &bound, nil); !errors.Is(err, errCNPGStreamingCutoverProof) || backupReads != 1 {
					t.Fatalf("terminal proof accepted or followed a replaced journal: %v", err)
				}
			}
			if validCNPGRecordedStreamingRecovery(database, nil) ||
				validCNPGRecordedStreamingRecovery(cnpgSource{Namespace: "kagent", Name: "kagent-db"}, &bound) ||
				!validCNPGRecordedStreamingRecovery(cnpgSource{Namespace: "umami", Name: "umami-db"}, nil) {
				t.Fatal("the recovery binding must be mandatory only for, and scoped to, the selected streaming database")
			}
		})
	}
}

func testCNPGPromotionArchiveReceipt(t *testing.T, database cnpgSource, recovery cnpgStreamingRecoveryRecord,
	bound cnpgRecordedStreamingRecovery, recoveryJournal object, observation cnpgObservation,
) {
	t.Helper()
	const namespace = "longhorn-system"
	native := func(id benchmarkResource, api, kind string) object {
		return object{"apiVersion": api, "kind": kind, "metadata": object{
			"name": id.Name, "namespace": id.Namespace, "uid": id.UID, "resourceVersion": "23",
		}}
	}
	resident := map[string]object{"configmap/" + bound.Journal.Name: recoveryJournal}
	var disks []cnpgRecoveryDiskBinding
	for i := 1; i <= 3; i++ {
		disks = append(disks, cnpgRecoveryDiskBinding{Node: fmt.Sprintf("worker-%d", i), DiskUUID: fmt.Sprintf("disk-%d", i)})
	}
	var replicas []object
	for i, purpose := range []string{"backup", "replay"} {
		cid, pid, vid := recovery.Resources[purpose], recovery.Resources[purpose+"-pv"], recovery.Resources[purpose+"-longhorn"]
		claim := native(cid, "v1", "PersistentVolumeClaim")
		valueObject(claim, "metadata")["annotations"] = object{cnpgStreamingRecoveryOwner: recovery.Run + ":" + recovery.Source}
		claim["spec"] = object{"volumeName": pid.Name, "storageClassName": "longhorn-v2"}
		claim["status"] = object{"phase": "Bound", "capacity": object{"storage": "5Gi"}}
		pv := native(pid, "v1", "PersistentVolume")
		pv["spec"] = object{"persistentVolumeReclaimPolicy": "Retain",
			"claimRef": object{"name": cid.Name, "namespace": cid.Namespace, "uid": cid.UID},
			"csi":      object{"driver": "driver.longhorn.io", "volumeHandle": vid.Name}}
		pv["status"] = object{"phase": "Bound"}
		vol := native(vid, "longhorn.io/v1beta2", "Volume")
		vol["spec"] = object{"dataEngine": "v2", "size": "5368709120", "numberOfReplicas": float64(3)}
		vol["status"] = object{"state": "detached"}
		ref := []any{object{"apiVersion": "longhorn.io/v1beta2", "kind": "Volume", "name": vid.Name, "uid": vid.UID}}
		attachment := native(benchmarkResource{vid.Name, namespace, fmt.Sprintf("55000000-0000-0000-0000-%012d", 20+i)},
			"longhorn.io/v1beta2", "VolumeAttachment")
		valueObject(attachment, "metadata")["ownerReferences"] = ref
		attachment["spec"] = object{"volume": vid.Name}
		resident["persistentvolumeclaim/"+cid.Name] = claim
		resident["persistentvolume/"+pid.Name] = pv
		resident["volumes.longhorn.io/"+vid.Name] = vol
		resident["volumeattachments.longhorn.io/"+vid.Name] = attachment
		for j, disk := range disks {
			replica := native(benchmarkResource{fmt.Sprintf("%s-%d", purpose, j), namespace,
				fmt.Sprintf("55000000-0000-0000-0001-%012d", 20+i*10+j)}, "longhorn.io/v1beta2", "Replica")
			valueObject(replica, "metadata")["ownerReferences"] = ref
			replica["spec"] = object{"volumeName": vid.Name, "volumeSize": "5368709120", "dataEngine": "v2",
				"nodeID": disk.Node, "diskID": disk.DiskUUID, "active": true, "healthyAt": "2026-12-03T14:00:00Z"}
			replica["status"] = object{"currentState": "stopped"}
			replicas = append(replicas, replica)
		}
	}
	journalName := cnpgSwitchoverJournalName(database)
	witness := umamiV2Promotion{Database: recovery.Cluster, StreamingRecovery: &bound}
	for _, missing := range []string{"", "backup", "replay"} {
		name := missing
		if missing == "" {
			name = "both retained volumes present"
		}
		t.Run(name, func(t *testing.T) {
			journal := native(benchmarkResource{journalName, namespace, "55000000-0000-0000-0000-000000000022"}, "v1", "ConfigMap")
			journal["data"] = object{"record": "the existing promotion intent"}
			absent := errors.New("retained Longhorn volume is absent")
			writes := 0
			c := client{context: "admin@prod", cnpgStreamingCutover: database,
				run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
					switch {
					case program == "gh" && data == nil && slices.Equal(args, []string{"api", "repos/devantler-tech/platform/actions/runs/" + recovery.Run + "/attempts/1"}):
						return json.Marshal(object{"id": json.Number(recovery.Run), "status": "completed", "conclusion": "success",
							"head_sha": recovery.workflowSource(), "head_branch": "main", "event": "workflow_dispatch",
							"run_attempt": 1, "path": ".github/workflows/prepare-longhorn-v2-node.yaml"})
					case program == "git" && data == nil && missing == "":
						return []byte(recovery.Source + "\trefs/heads/main\n"), nil
					case program == "kubectl" && len(args) >= 5:
						key := args[3] + "/" + args[4]
						if args[2] == "patch" && key == "configmap/"+journalName && missing == "" {
							var changes []object
							if err := json.Unmarshal(data, &changes); err != nil || len(changes) == 0 ||
								!reflect.DeepEqual(changes[len(changes)-1], object{"op": "add", "path": "/data/verified", "value": "v2-primary"}) {
								t.Fatalf("unexpected receipt patch: %s", data)
							}
							writes++
							valueObject(journal, "data")["verified"] = "v2-primary"
							return []byte("configmap/" + journalName), nil
						}
						if args[2] == "get" && data == nil {
							switch key {
							case "configmap/" + journalName:
								return json.Marshal(journal)
							case "replicas.longhorn.io/--output=json":
								return json.Marshal(object{"kind": "List", "items": replicas})
							case "pods/--output=json", "volumeattachments.storage.k8s.io/--output=json":
								return []byte(`{"kind":"List","items":[]}`), nil
							}
							if missing != "" && key == "volumes.longhorn.io/"+recovery.Resources[missing+"-longhorn"].Name {
								return nil, absent
							}
							if obj, ok := resident[key]; ok {
								return json.Marshal(obj)
							}
						}
					}
					t.Fatalf("unexpected native command: %s %v", program, args)
					return nil, nil
				}}
			err := recordCNPGV2Promotion(t.Context(), c, recovery.Source, journal, witness, observation, disks)
			if missing == "" && (err != nil || writes != 1) {
				t.Fatalf("expected one terminal receipt with both retained volumes, got %d writes and %v", writes, err)
			}
			if missing != "" && (!errors.Is(err, absent) || writes != 0) {
				t.Fatalf("missing retained %s must block the receipt, got %d writes and %v", missing, writes, err)
			}
		})
	}
}
