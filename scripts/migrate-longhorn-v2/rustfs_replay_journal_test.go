package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestRustFSReplayRecordBindsTheArchiveAndOwnedScratchResources(t *testing.T) {
	const run = "12345678901"
	namespace := rustFSReplayNamespacePrefix + run
	scope := rustFSReplayFixtureScope()
	observation := rustFSReplayObservation{
		CopyJournal: benchmarkResource{Name: rustFSCopyJournalName, Namespace: rustFSReplayJournalNamespace, UID: rustFSFixtureUID(30)},
		Claim:       benchmarkResource{Name: rustFSTarget, Namespace: rustFSNamespace, UID: rustFSFixtureUID(31)},
		Pod:         scope.Pod, Archive: scope, ObjectWitness: strings.Repeat("a", 64),
	}
	digest, err := observation.confirmation()
	if err != nil {
		t.Fatal(err)
	}
	scratchClaim := rustFSFixtureUID(40)
	volume := "pvc-" + scratchClaim
	create := func(complete bool) rustFSReplayRecord {
		record := rustFSReplayRecord{
			Run: run, Source: strings.Repeat("b", 40), CutoverRun: "12345678900", Confirmation: digest,
			Executor: "platform-storage-executor", HelperDigest: strings.Repeat("c", 64),
			Observation: observation, Resources: []rustFSReplayResource{},
		}
		if complete {
			record.Resources = []rustFSReplayResource{
				{"policy", benchmarkResource{namespace, "", rustFSFixtureUID(35)}},
				{"binding", benchmarkResource{namespace, "", rustFSFixtureUID(36)}},
				{"namespace", benchmarkResource{namespace, "", rustFSFixtureUID(37)}},
				{"network", benchmarkResource{namespace, namespace, rustFSFixtureUID(38)}},
				{"claim", benchmarkResource{rustFSReplayClaim, namespace, scratchClaim}},
				{"modifiers", benchmarkResource{namespace + "-modifiers", "velero", rustFSFixtureUID(41)}},
				{"restore", benchmarkResource{namespace, "velero", rustFSFixtureUID(42)}},
				{"transfer-pod", benchmarkResource{scope.Pod.Name, namespace, rustFSFixtureUID(43)}},
				{"pv", benchmarkResource{volume, "", rustFSFixtureUID(45)}},
				{"volume", benchmarkResource{volume, rustFSReplayJournalNamespace, rustFSFixtureUID(46)}},
				{"transfer", benchmarkResource{"isolated-transfer", "velero", rustFSFixtureUID(44)}},
				{"credential", benchmarkResource{rustFSReplaySecret, namespace, rustFSFixtureUID(47)}},
				{"reader", benchmarkResource{rustFSReplayApp, namespace, rustFSFixtureUID(48)}},
			}
		}
		return record
	}
	for _, fullyAllocated := range []bool{false, true} {
		record := create(fullyAllocated)
		if fullyAllocated {
			record.Compared, record.Retiring, record.Retired = true, true, true
		} else {
			record.Pending = "policy"
		}
		cm, err := record.manifest()
		if err != nil {
			t.Fatalf("journal state should be valid: %v", err)
		}
		meta := valueObject(cm, "metadata")
		meta["uid"], meta["resourceVersion"] = rustFSFixtureUID(50), "1"
		id := benchmarkIdentity(cm)
		got, err := rustFSReadReplayJournal(cm, id)
		if err != nil || got.Retired != fullyAllocated || got.Pending != record.Pending {
			t.Fatalf("journal receipt did not round-trip: %v", err)
		}
		data := valueObject(cm, "data")
		raw := []byte(data["record"].(string))
		data["record"] = string(append([]byte(`{"Run":"unowned",`), raw[1:]...))
		if _, err := rustFSReadReplayJournal(cm, id); err == nil {
			t.Fatal("duplicate ownership field was accepted")
		}
	}
	for _, test := range []struct {
		name   string
		mutate func(*rustFSReplayRecord)
	}{
		{"unconfirmed backup", func(r *rustFSReplayRecord) { r.Observation.Archive.Backup.Snapshot = strings.Repeat("f", 64) }},
		{"simultaneous copy and replay", func(r *rustFSReplayRecord) { r.CutoverRun = r.Run }},
		{"archive UID on restored pod", func(r *rustFSReplayRecord) { r.Resources[7].Identity.UID = scope.Pod.UID }},
		{"V2 production claim considered scratch", func(r *rustFSReplayRecord) { r.Resources[4].Identity = observation.Claim }},
		{"different PV", func(r *rustFSReplayRecord) { r.Resources[8].Identity.Name = "pvc-" + rustFSFixtureUID(51) }},
		{"out of order intent", func(r *rustFSReplayRecord) { r.Resources = r.Resources[:1]; r.Pending = "namespace" }},
		{"unverified scratch retirement", func(r *rustFSReplayRecord) { r.Retiring = true }},
		{"retirement without retirement intent", func(r *rustFSReplayRecord) { r.Compared, r.Retired = true, true }},
	} {
		t.Run(test.name, func(t *testing.T) {
			record := create(true)
			test.mutate(&record)
			if _, err := record.manifest(); err == nil {
				raw, _ := json.Marshal(record)
				t.Fatalf("unsafe state was accepted: %s", raw)
			}
		})
	}
	for _, trial := range []struct {
		name, conclusion            string
		compared, wrongRun, drifted bool
		wrongDigest, wantRecovery   bool
	}{
		{name: "verified but interrupted", conclusion: "failure", compared: true, wantRecovery: true},
		{name: "cancelled after comparison", conclusion: "cancelled", compared: true, wantRecovery: true},
		{name: "comparison absent", conclusion: "failure"},
		{name: "previous success", conclusion: "success", compared: true},
		{name: "other workflow ID", conclusion: "failure", compared: true, wrongRun: true},
		{name: "confirmation mismatch", conclusion: "failure", compared: true, wrongDigest: true},
		{name: "journal revised during read", conclusion: "failure", compared: true, drifted: true},
	} {
		t.Run(trial.name, func(t *testing.T) {
			record := create(true)
			record.Compared = trial.compared
			cm, err := record.manifest()
			if err != nil {
				t.Fatal(err)
			}
			metadata := valueObject(cm, "metadata")
			metadata["uid"], metadata["resourceVersion"] = rustFSFixtureUID(50), "1"
			prior := object{"status": "completed", "conclusion": trial.conclusion, "head_sha": record.Source,
				"head_branch": "main", "event": "workflow_dispatch", "run_attempt": 1, "workflow_id": 401122310,
				"path": ".github/workflows/prepare-longhorn-v2-node.yaml"}
			if trial.wrongRun {
				prior["workflow_id"] = 1
			}
			reads := 0
			c := client{context: "admin@prod", run: func(_ context.Context, payload []byte, command string, args ...string) ([]byte, error) {
				if len(payload) != 0 {
					t.Fatal("the recovery observation attempted a write")
				}
				if command == "gh" && slices.Equal(args, []string{"api", "repos/devantler-tech/platform/actions/runs/" + run + "/attempts/1"}) {
					return json.Marshal(prior)
				}
				if command != "kubectl" || !slices.Contains(args, "get") ||
					!slices.Contains(args, "configmap") || !slices.Contains(args, namespace) {
					return nil, errors.New("unexpected recovery observation")
				}
				reads++
				if trial.drifted && reads == 2 {
					metadata["resourceVersion"] = "2"
				}
				return json.Marshal(cm)
			}}
			request := rustFSReplayRecovery{Run: run, Source: record.Source, Confirmation: record.Confirmation}
			if trial.wrongDigest {
				request.Confirmation = strings.Repeat("e", 64)
			}
			journal, err := c.readInterruptedRustFSReplay(t.Context(), request)
			if trial.wantRecovery {
				if err != nil || journal.identity.UID != rustFSFixtureUID(50) || reads != 2 {
					t.Fatalf("the exact interrupted comparison was refused: %v", err)
				}
			} else if err == nil {
				t.Fatal("unqualified scratch retirement was authorized")
			}
		})
	}
	for _, trial := range []struct {
		name, earlierRun                        string
		replaced, wantReader, wantRetirementCAS bool
	}{
		{name: "normal retirement still verifies the reader", wantReader: true},
		{name: "interrupted retirement uses the durable comparison", earlierRun: run, wantRetirementCAS: true},
		{name: "foreign earlier run cannot use the comparison", earlierRun: "12345678909"},
		{name: "changed restore is kept for investigation", earlierRun: run, replaced: true},
	} {
		t.Run(trial.name, func(t *testing.T) {
			record := create(true)
			record.Compared = true
			assets, err := rustFSReplayAssets(run, scope, "docker.io/velero/velero@sha256:"+record.HelperDigest)
			if err != nil {
				t.Fatal(err)
			}
			restore := assets.restore
			metadata := valueObject(restore, "metadata")
			metadata["uid"], metadata["resourceVersion"] = record.resource("restore").UID, "10"
			restore["status"] = object{"phase": "Completed", "completionTimestamp": "2026-12-12T02:20:00Z"}
			if trial.replaced {
				metadata["uid"] = rustFSFixtureUID(99)
			}
			reader, journal := false, false
			source := strings.Repeat("d", 40)
			fake := client{context: "admin@prod", run: func(_ context.Context, payload []byte, program string, args ...string) ([]byte, error) {
				if len(payload) != 0 {
					t.Fatal("the test must stop before any cleanup write")
				}
				if program == "git" {
					return []byte(source + "\trefs/heads/main\n"), nil
				}
				switch {
				case slices.Contains(args, "restores.velero.io"):
					return json.Marshal(restore)
				case slices.Contains(args, "pod"):
					reader = true
				case slices.Contains(args, "configmap"):
					journal = true
				default:
					t.Fatalf("unexpected API read %v", args)
				}
				return nil, errors.New("stop at the next gate")
			}}
			receipt := rustFSReplayJournal{
				identity: benchmarkResource{Name: namespace, Namespace: rustFSReplayJournalNamespace, UID: rustFSFixtureUID(50)},
				record:   record,
			}
			plan := rustFSReplayPlan{Source: record.Observation, Assets: assets}
			if err := receipt.retire(t.Context(), fake, source, trial.earlierRun, plan); err == nil ||
				reader != trial.wantReader || journal != trial.wantRetirementCAS {
				t.Fatalf("unexpected retirement gate, reader=%v journal=%v error=%v", reader, journal, err)
			}
		})
	}
}
