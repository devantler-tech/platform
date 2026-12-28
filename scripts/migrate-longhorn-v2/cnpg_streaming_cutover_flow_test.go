package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"cel.dev/cel-go/cel"
)

const (
	streamingCutoverSource      = "23494e7388b3b1a7fc27da52f9ef5799cfb6ef10"
	streamingCutoverRecoveryRun = "49044444444"
)

// streamingCutoverCluster answers the native reads of one healthy database and
// its completed recovery. It stops each flow at its first storage read, which
// only a flow that accepted the recovery journal makes.
type streamingCutoverCluster struct {
	t             *testing.T
	observation   cnpgObservation
	recovery      object
	switchover    object
	runConclusion string
	storageReads  int
	promotions    int
}

func newStreamingCutoverCluster(t *testing.T) *streamingCutoverCluster {
	t.Helper()
	observation := cnpgStreamingStandbyStageFixture(t)
	const clusterUID = "55000000-0000-0000-0000-000000000001"
	valueObject(observation.Cluster, "metadata")["uid"] = clusterUID
	for _, pod := range observation.Pods {
		value(pod, "metadata", "ownerReferences").([]any)[0].(object)["uid"] = clusterUID
	}
	const ns, prefix = "ate-system", "lh-cnpg-stream-" + streamingCutoverRecoveryRun
	backup := benchmarkResource{Namespace: ns, Name: prefix + "-backup", UID: "55000000-0000-0000-0000-000000000006"}
	replay := benchmarkResource{Namespace: ns, Name: prefix + "-replay", UID: "55000000-0000-0000-0000-000000000009"}
	sourcePV := benchmarkResource{Name: "pvc-55000000-0000-0000-0000-000000000002", UID: "55000000-0000-0000-0000-000000000003"}
	record, err := json.Marshal(cnpgStreamingRecoveryRecord{
		Version: 1, Run: streamingCutoverRecoveryRun, Source: streamingCutoverSource, Node: "prod-worker-1", Database: "substrate-db",
		Phase: "verified-retained", Cluster: benchmarkIdentity(observation.Cluster),
		Standby:  benchmarkResource{Namespace: ns, Name: "substrate-db-3", UID: "55000000-0000-0000-0000-000000000004"},
		SourcePV: sourcePV, SourceLH: benchmarkResource{Namespace: "longhorn-system", Name: sourcePV.Name, UID: "55000000-0000-0000-0000-000000000005"},
		Barrier: postgresState{SystemID: "1234567890123456789", Timeline: "7", InRecovery: true, ReplayLSN: "2/1"},
		Resources: map[string]benchmarkResource{
			"backup": backup, "backup-pv": {Name: "pvc-" + backup.UID, UID: "55000000-0000-0000-0000-000000000007"},
			"backup-longhorn": {Namespace: "longhorn-system", Name: "pvc-" + backup.UID, UID: "55000000-0000-0000-0000-000000000008"},
			"replay":          replay, "replay-pv": {Name: "pvc-" + replay.UID, UID: "55000000-0000-0000-0000-000000000010"},
			"replay-longhorn": {Namespace: "longhorn-system", Name: "pvc-" + replay.UID, UID: "55000000-0000-0000-0000-000000000011"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return &streamingCutoverCluster{t: t, observation: observation, runConclusion: "success", recovery: object{
		"apiVersion": "v1", "kind": "ConfigMap", "data": object{"record": string(record)},
		"metadata": object{"name": "lh-cnpg-stream-substrate-db", "namespace": "longhorn-system",
			"uid": "55000000-0000-0000-0000-000000000012", "resourceVersion": "17",
			"annotations": object{cnpgStreamingRecoveryOwner: streamingCutoverRecoveryRun + ":" + streamingCutoverSource}},
	}}
}

func (s *streamingCutoverCluster) client() client {
	return client{context: "admin@prod", run: s.run, cnpgStreamingCutover: cnpgSource{Namespace: "ate-system", Name: "substrate-db"}}
}

func (s *streamingCutoverCluster) run(_ context.Context, input []byte, program string, args ...string) ([]byte, error) {
	switch {
	case program == "git":
		return []byte(streamingCutoverSource + "\trefs/heads/main\n"), nil
	case program == "gh":
		return json.Marshal(object{"id": json.Number(streamingCutoverRecoveryRun), "status": "completed", "conclusion": s.runConclusion,
			"head_sha": streamingCutoverSource, "head_branch": "main", "event": "workflow_dispatch", "run_attempt": 1,
			"path": ".github/workflows/prepare-longhorn-v2-node.yaml"})
	case program == "kubectl" && len(args) > 4 && args[2] == "exec":
		return json.Marshal(s.observation.States[args[3]])
	case program == "kubectl" && len(args) > 4 && args[2] == "get":
		return s.read(args[3], args[4])
	case program == "kubectl" && len(args) > 4 && args[2] == "patch" && args[3] == "configmap" && s.switchover != nil:
		var changes []object
		if err := json.Unmarshal(input, &changes); err != nil {
			return nil, err
		}
		valueObject(s.switchover, "data")["record"] = changes[len(changes)-1]["value"]
		return nil, nil
	case program == "kubectl" && slices.Contains(args, "clusters.postgresql.cnpg.io"):
		s.promotions++
		return nil, errors.New("the promotion request escaped the recovery check")
	}
	s.t.Fatalf("unexpected command: %s %v", program, args)
	return nil, nil
}

func (s *streamingCutoverCluster) read(kind, name string) ([]byte, error) {
	switch kind {
	case "cluster.postgresql.cnpg.io", "clusters.postgresql.cnpg.io":
		return json.Marshal(s.observation.Cluster)
	case "pods":
		return json.Marshal(object{"items": s.observation.Pods})
	case "pod":
		return json.Marshal(cnpgRecoveryPodByName(s.observation.Pods, name))
	case "configmap":
		if name == text(s.recovery, "metadata", "name") {
			return json.Marshal(s.recovery)
		}
		if s.switchover != nil && name == text(s.switchover, "metadata", "name") {
			return json.Marshal(s.switchover)
		}
		s.storageReads++
		return nil, errors.New("stop at the recorded storage")
	case "persistentvolumeclaim":
		s.storageReads++
		return nil, errors.New("stop at the retained backup volume")
	case "persistentvolume":
		return []byte("{}"), nil
	}
	s.t.Fatalf("unexpected native read: %s %s", kind, name)
	return nil, nil
}

func (s *streamingCutoverCluster) replacement(bound cnpgRecordedStreamingRecovery) *umamiStandbyReplacementJournal {
	member := func(name string) benchmarkResource {
		return benchmarkIdentity(cnpgRecoveryPodByName(s.observation.Pods, name))
	}
	primary, spare := member("substrate-db-1"), member("substrate-db-3")
	return &umamiStandbyReplacementJournal{c: s.client(), record: umamiStandbyReplacementRecord{
		Run: "49055555555", Source: streamingCutoverSource, Primary: primary,
		OtherPods: map[string]benchmarkResource{primary.Name: primary, spare.Name: spare},
		Original: cnpgStandbyCutover{Database: benchmarkIdentity(s.observation.Cluster), Consumer: member("substrate-db-2"),
			Spare: cnpgRecoveredStorage{Pod: spare}, StreamingRecovery: &bound},
	}}
}

func (s *streamingCutoverCluster) promote(ctx context.Context, bound cnpgRecordedStreamingRecovery) error {
	const since, previous, target = "2026-12-24T06:00:00Z", "substrate-db-1", "substrate-db-3"
	valueObject(s.observation.Cluster, "status")["targetPrimaryTimestamp"] = since
	record := umamiV2PromotionRecord{Source: streamingCutoverSource, Run: "49055555555", Target: target, Witness: umamiV2Promotion{
		Database: benchmarkIdentity(s.observation.Cluster), Generation: 1, PreviousTargetSince: since, StreamingRecovery: &bound,
		Previous:      benchmarkIdentity(cnpgRecoveryPodByName(s.observation.Pods, previous)),
		PreviousState: s.observation.States[previous],
	}}
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	database := cnpgSource{Namespace: "ate-system", Name: "substrate-db"}
	s.switchover = object{"apiVersion": "v1", "kind": "ConfigMap", "data": object{"record": string(raw)}, "metadata": object{
		"name": cnpgSwitchoverJournalName(database), "namespace": umamiV2SwitchoverNamespace,
		"uid": "55000000-0000-0000-0000-000000000022", "resourceVersion": "23"}}
	return promoteRecordedUmamiWriter(ctx, s.client(), streamingCutoverSource, s.switchover, record, nil)
}

// Each write path must bind the recovery journal recorded at its start, so a
// journal replaced or lost later stops it before the backup check and the write.
func TestCNPGStreamingCutoverRechecksItsRecordedRecoveryBeforeEveryWrite(t *testing.T) {
	paths := map[string]func(context.Context, *streamingCutoverCluster, cnpgRecordedStreamingRecovery) error{
		"standby eviction": func(ctx context.Context, s *streamingCutoverCluster, bound cnpgRecordedStreamingRecovery) error {
			// The original claim is already out of the operator's inventory.
			status := valueObject(s.observation.Cluster, "status")
			status["instances"], status["healthyPVC"] = float64(2), []any{"substrate-db-1", "substrate-db-3"}
			return verifyUmamiSpareBeforeRetirement(ctx, s.replacement(bound))
		},
		"name recovery": func(ctx context.Context, s *streamingCutoverCluster, bound cnpgRecordedStreamingRecovery) error {
			return verifyUmamiNameReleaseArchive(ctx, s.replacement(bound))
		},
		"rebuilt standby": func(ctx context.Context, s *streamingCutoverCluster, bound cnpgRecordedStreamingRecovery) error {
			journal := s.replacement(bound)
			retired := journal.record.Original.Consumer
			retired.UID = "55000000-0000-0000-0000-000000000031"
			retired.Name = "substrate-db-4"
			journal.record.Original.Consumer = retired
			_, err := readUmamiReplacementStorage(ctx, journal)
			return err
		},
		"primary switchover": func(ctx context.Context, s *streamingCutoverCluster, bound cnpgRecordedStreamingRecovery) error {
			return s.promote(ctx, bound)
		},
	}
	for path, run := range paths {
		for _, trial := range []struct {
			name     string
			change   func(*streamingCutoverCluster)
			accepted bool
		}{
			{name: "recorded recovery", accepted: true},
			{name: "replaced journal", change: func(s *streamingCutoverCluster) {
				valueObject(s.recovery, "metadata")["uid"] = "55000000-0000-0000-0000-000000000013"
			}},
			{name: "failed recovery run", change: func(s *streamingCutoverCluster) { s.runConclusion = "failure" }},
			{name: "unproven history fork", change: func(s *streamingCutoverCluster) {
				for name, state := range s.observation.States {
					state.Timeline = "8"
					s.observation.States[name] = state
				}
			}},
		} {
			t.Run(path+"/"+trial.name, func(t *testing.T) {
				cluster := newStreamingCutoverCluster(t)
				bound := captureCNPGStreamingRecovery(cluster.recovery)
				if trial.change != nil {
					trial.change(cluster)
				}
				err := run(t.Context(), cluster, bound)
				if err == nil || errors.Is(err, errCNPGStreamingCutoverProof) == trial.accepted ||
					(cluster.storageReads > 0) != trial.accepted || cluster.promotions != 0 {
					t.Fatalf("unexpected recovery check: storage reads=%d promotions=%d err=%v", cluster.storageReads, cluster.promotions, err)
				}
			})
		}
	}
}

func streamingCutoverMember(name, n string) benchmarkResource {
	return benchmarkResource{Name: name, Namespace: "ate-system", UID: "56000000-0000-0000-0000-0000000000" + n}
}

func streamingCutoverReplacementRecord() umamiStandbyReplacementRecord {
	id := streamingCutoverMember
	cluster, primary, spare := id("substrate-db", "01"), id("substrate-db-1", "02"), id("substrate-db-3", "03")
	claim := id("substrate-db-2", "05")
	pv := benchmarkResource{Name: "pvc-" + claim.UID, UID: "56000000-0000-0000-0000-000000000006"}
	return umamiStandbyReplacementRecord{
		Version: 1, Run: "49055555555", Source: streamingCutoverSource, Primary: primary, Phase: umamiReplacementEvictionPending,
		OtherPods: map[string]benchmarkResource{primary.Name: primary, spare.Name: spare},
		Original: cnpgStandbyCutover{Database: cluster, Consumer: id("substrate-db-2", "04"), Claim: claim, PV: pv,
			Volume:          benchmarkResource{Name: pv.Name, Namespace: "longhorn-system", UID: "56000000-0000-0000-0000-000000000007"},
			Budget:          id("substrate-db", "08"),
			ConsumerVersion: "1", BudgetVersion: "1", Spare: cnpgRecoveredStorage{Cluster: cluster, Pod: spare}},
	}
}

// A replacement cancelled after its eviction request leaves the same recorded
// phase as a failed one, so name recovery must be able to finish both.
func TestCNPGNameRecoveryContinuesEveryInterruptedEviction(t *testing.T) {
	bound := captureCNPGStreamingRecovery(newStreamingCutoverCluster(t).recovery)
	record := streamingCutoverReplacementRecord()
	record.Original.StreamingRecovery = &bound
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	const uid = "56000000-0000-0000-0000-000000000011"
	journal := object{"apiVersion": "v1", "kind": "ConfigMap", "data": object{"record": string(raw)}, "metadata": object{
		"name": umamiStandbyJournalName(record), "namespace": umamiStandbyJournalNamespace, "uid": uid, "resourceVersion": "1",
		"labels": object{"app.kubernetes.io/managed-by": "github-actions", "storage.platform.devantler.tech/recovery-run": record.Run}}}
	input := umamiStandbyNameRecovery{
		original: umamiStandbyResume{target: "substrate-db-2", run: record.Run, source: record.Source, uid: uid},
		eviction: umamiReplacementOwner{Run: record.Run, Source: record.Source}, joinUID: "56000000-0000-0000-0000-000000000012",
	}
	for conclusion, accepted := range map[string]bool{"failure": true, "cancelled": true, "timed_out": true, "success": false} {
		t.Run(conclusion, func(t *testing.T) {
			continued := false
			c := client{context: "admin@prod", run: func(_ context.Context, _ []byte, program string, args ...string) ([]byte, error) {
				switch {
				case program == "gh":
					return json.Marshal(object{"id": json.Number(record.Run), "status": "completed", "conclusion": conclusion,
						"head_sha": record.Source, "head_branch": "main", "event": "workflow_dispatch", "run_attempt": 1,
						"path": ".github/workflows/prepare-longhorn-v2-node.yaml"})
				case program == "kubectl" && len(args) > 3 && args[2] == "get" && args[3] == "configmap":
					return json.Marshal(journal)
				case program == "kubectl" && len(args) > 3 && args[2] == "get" && args[3] == "clusters.postgresql.cnpg.io":
					continued = true
					return nil, errors.New("stop at the surviving members")
				}
				t.Fatalf("unexpected command: %s %v", program, args)
				return nil, nil
			}}
			owner := umamiReplacementOwner{Run: "49066666666", Source: strings.Repeat("b", 40)}
			if err := runUmamiNameRecovery(t.Context(), c, input, owner); err == nil || continued != accepted {
				t.Fatalf("a %s eviction run continued=%t: %v", conclusion, continued, err)
			}
		})
	}
}

func TestCNPGStreamingCutoverRecordsRequireTheirOwnRecovery(t *testing.T) {
	database := cnpgSource{Namespace: "ate-system", Name: "substrate-db"}
	bound := captureCNPGStreamingRecovery(newStreamingCutoverCluster(t).recovery)
	foreign := bound
	foreign.Journal.Name = "lh-cnpg-stream-kagent-db"
	replacement := streamingCutoverReplacementRecord()
	cluster, primary, spare := replacement.Original.Database, replacement.Primary, replacement.Original.Spare.Pod
	promotion := umamiV2PromotionRecord{Source: streamingCutoverSource, Run: "49055555555", Target: spare.Name, Witness: umamiV2Promotion{
		Database: cluster, Previous: primary, Generation: 1, PreviousTargetSince: "2026-12-24T06:00:00Z",
		PreviousState: postgresState{SystemID: "1234567890123456789", Timeline: "7", FlushLSN: "2/100"},
		Standbys:      map[string]cnpgRecoveredStorage{spare.Name: {Pod: spare}, "substrate-db-4": {Pod: streamingCutoverMember("substrate-db-4", "09")}},
	}}
	for _, trial := range []struct {
		name     string
		recovery *cnpgRecordedStreamingRecovery
		accepted bool
	}{{"own recovery", &bound, true}, {"no recovery", nil, false}, {"another database's recovery", &foreign, false}} {
		t.Run(trial.name, func(t *testing.T) {
			replacement.Original.StreamingRecovery, promotion.Witness.StreamingRecovery = trial.recovery, trial.recovery
			if validUmamiOriginalReplacement(replacement) != trial.accepted {
				t.Error("the standby replacement record did not require its own recovery")
			}
			raw, err := json.Marshal(promotion)
			if err != nil {
				t.Fatal(err)
			}
			journal := object{"apiVersion": "v1", "kind": "ConfigMap", "data": object{"record": string(raw)}, "metadata": object{
				"name": cnpgSwitchoverJournalName(database), "namespace": umamiV2SwitchoverNamespace, "resourceVersion": "12",
				"uid": "56000000-0000-0000-0000-000000000010",
				"labels": object{"app.kubernetes.io/managed-by": "github-actions",
					"storage.platform.devantler.tech/recovery-run": promotion.Run}}}
			if _, err := bindCNPGPromotionRecord(database, journal, primary.Name, spare.Name); (err == nil) != trial.accepted {
				t.Errorf("the switchover record did not require its own recovery: %v", err)
			}
		})
	}
}

func TestInterruptedMigrationRunsAreFirstAttemptsWithoutSuccess(t *testing.T) {
	for conclusion, accepted := range map[string]bool{"failure": true, "cancelled": true, "timed_out": true, "success": false, "skipped": false, "": false} {
		if (finishedMigrationRun{Attempt: 1, Conclusion: conclusion}).interruptedFirstAttempt() != accepted ||
			(finishedMigrationRun{Attempt: 2, Conclusion: conclusion}).interruptedFirstAttempt() {
			t.Errorf("incorrect interrupted attempt for %q", conclusion)
		}
	}
}

// The migration steps select themselves by operation. An operation missing from
// one condition would run no step, or two steps against production.
func TestEveryDispatchedOperationSelectsExactlyOneMigrationStep(t *testing.T) {
	workflow := migrationDispatchWorkflow(t)
	env, err := cel.NewEnv(cel.Variable("inputs", cel.DynType))
	if err != nil {
		t.Fatal(err)
	}
	steps := map[string]cel.Program{}
	items, _ := value(workflow, "jobs", "prepare", "steps").([]any)
	for _, item := range items {
		step, _ := item.(object)
		if !strings.Contains(text(step, "run"), "go run ./scripts/migrate-longhorn-v2") {
			continue
		}
		condition := strings.TrimSpace(text(step, "if"))
		condition = strings.TrimSuffix(strings.TrimPrefix(condition, "${{"), "}}")
		ast, issues := env.Compile(condition)
		if issues != nil && issues.Err() != nil {
			t.Fatalf("the condition of %q is outside the plain comparisons this test reads: %v", text(step, "name"), issues.Err())
		}
		program, err := env.Program(ast)
		if err != nil {
			t.Fatal(err)
		}
		steps[text(step, "name")] = program
	}
	operations, _ := value(workflow, "on", "workflow_dispatch", "inputs", "operation", "options").([]any)
	for _, operation := range []string{observeCNPGV1StandbyOperation, replaceCNPGV1StandbyOperation, resumeCNPGV1StandbyOperation,
		recoverCNPGV1StandbyOperation, switchCNPGPrimaryOperation, returnCNPGPrimaryOperation} {
		if !slices.Contains(operations, any(operation)) {
			t.Errorf("%s cannot be dispatched", operation)
		}
	}
	if len(steps) < 2 || len(operations) == 0 {
		t.Fatalf("found %d migration steps and %d operations", len(steps), len(operations))
	}
	for _, operation := range operations {
		var selected []string
		for name, program := range steps {
			result, _, err := program.Eval(map[string]any{"inputs": map[string]any{"operation": operation}})
			if err != nil {
				t.Fatal(err)
			}
			if result.Value() == true {
				selected = append(selected, name)
			}
		}
		if len(selected) != 1 {
			t.Errorf("%v selects %d migration steps: %v", operation, len(selected), selected)
		}
	}
}
