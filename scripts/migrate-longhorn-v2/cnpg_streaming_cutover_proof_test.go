package main

import (
	"encoding/json"
	"strings"
	"testing"
)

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
	}{
		{name: "completed recovery"},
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
			if (err == nil) != (trial.change == nil) || err == nil && (got.Run != run || got.Resources["backup"] != backup) {
				t.Fatalf("unexpected proof admission: %v", err)
			}
		})
	}
}
