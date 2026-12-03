package main

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
)

func TestCorootClickHouseReadOnlyQueueErrorNeedsCurrentWritableReplica(t *testing.T) {
	members := [2]string{"member-0", "member-1"}
	first := corootClickHouseReplica{
		Database: "app", Name: "events", Engine: "ReplicatedMergeTree", Replica: members[1],
		KeeperPath: "/app/events", ReadOnly: "0", SessionExpired: "0", PartsToCheck: "0",
		ActiveReplicas: 2, TotalReplicas: 2, ActiveReplicaNames: members[:],
		DelaySeconds: "0", KeeperErrorAbsent: 1, QueueErrorCode: 242, QueueReadOnlyUpdate: 1,
		QueueDepth: "0", FutureParts: "0", LostParts: "0", LastQueueUpdateUnix: 99,
		LogMaximum: 51, LogPointer: 52, KeeperReadAtUnix: 101,
		keeperError: corootClickHouseKeeperError{LastErrorUnix: 100, ReadAtUnix: 102, Count: 3},
	}
	for _, tt := range []struct {
		name   string
		change func(*corootClickHouseReplica)
		pass   bool
	}{
		{name: "both samples are writable", change: func(*corootClickHouseReplica) {}, pass: true},
		{name: "currently read-only", change: func(r *corootClickHouseReplica) { r.ReadOnly = "1" }},
		{name: "another 242 in the same second", change: func(r *corootClickHouseReplica) { r.keeperError.Count++ }},
		{name: "no local error ledger", change: func(r *corootClickHouseReplica) { r.keeperError.Count = 0 }},
		{name: "different exception text", change: func(r *corootClickHouseReplica) { r.QueueReadOnlyUpdate = 0 }},
		{name: "different exception code", change: func(r *corootClickHouseReplica) { r.QueueErrorCode = 999 }},
		{name: "log records left to apply", change: func(r *corootClickHouseReplica) { r.LogMaximum++ }},
		{name: "a lost part", change: func(r *corootClickHouseReplica) { r.LostParts = "1" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			after := first
			after.KeeperReadAtUnix, after.keeperError.ReadAtUnix = 103, 104
			tt.change(&after)
			if after.queueHoldReason() == "" {
				t.Fatal("one observation must not qualify a prior read-only state")
			}
			after.quietKeeperHold = quietClickHouseKeeperHold(first, after, members)
			after.quietKeeperRead = after.quietKeeperHold == ""
			if (after.queueHoldReason() == "") != tt.pass {
				t.Fatalf("unexpected read-only queue proof: %q", after.queueHoldReason())
			}
		})
	}
}

func TestCorootClickHouseReadOnlyQueueReaderChecksBothErrorLedgers(t *testing.T) {
	members := [2]string{corootClickHouseController + "-0", corootClickHouseController + "-1"}
	member := corootClickHouseSource{Pod: benchmarkResource{
		Name: members[1], Namespace: corootClickHouseNamespace, UID: "a61cc896-ab5f-498f-b1fc-b55febb32b66",
	}}
	replica := corootClickHouseReplica{
		Database: "app", Name: "events", Engine: "ReplicatedMergeTree", Replica: members[1],
		KeeperPath: "/app/events", ReadOnly: "0", SessionExpired: "0", PartsToCheck: "0",
		ActiveReplicas: 2, TotalReplicas: 2, ActiveReplicaNames: members[:],
		DelaySeconds: "0", KeeperErrorAbsent: 1, QueueErrorCode: 242, QueueReadOnlyUpdate: 1,
		QueueDepth: "0", FutureParts: "0", LostParts: "0", LastQueueUpdateUnix: 99,
		LogMaximum: 51, LogPointer: 52, KeeperReadAtUnix: 101,
	}
	queries := []string{corootClickHouseReplicasQuery, corootClickHouseReadOnlyErrorQuery,
		corootClickHouseReplicasQuery, corootClickHouseReadOnlyErrorQuery}
	for _, trial := range []struct {
		name         string
		secondLedger string
		qualifies    bool
	}{
		{name: "stable ledger", secondLedger: `{"LastErrorUnix":100,"ReadAtUnix":104,"Count":"3"}`, qualifies: true},
		{name: "new error in the same second", secondLedger: `{"LastErrorUnix":100,"ReadAtUnix":104,"Count":"4"}`},
	} {
		t.Run(trial.name, func(t *testing.T) {
			var reads int
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if reads >= len(queries) || data != nil || program != "kubectl" ||
					!slices.Contains(args, member.Pod.Name) || !slices.Contains(args, "--readonly=1") ||
					args[len(args)-1] != queries[reads] {
					t.Fatal("expected scoped replica and code-242 ledger queries")
				}
				reads++
				switch reads {
				case 1:
					return json.Marshal(replica)
				case 2:
					return []byte(`{"LastErrorUnix":100,"ReadAtUnix":102,"Count":"3"}`), nil
				case 3:
					sample := replica
					sample.KeeperReadAtUnix = 103
					return json.Marshal(sample)
				default:
					return []byte(trial.secondLedger), nil
				}
			}}
			rows, err := c.readCorootClickHouseReplicas(t.Context(), member, members)
			if err != nil || len(rows) != 1 || reads != len(queries) {
				t.Fatalf("the reader did not complete both observations after %d queries: %v", reads, err)
			}
			if qualified := rows[0].queueHoldReason() == ""; qualified != trial.qualifies {
				t.Fatalf("qualified = %v, want %v (%s)", qualified, trial.qualifies, rows[0].queueHoldReason())
			}
		})
	}
}
