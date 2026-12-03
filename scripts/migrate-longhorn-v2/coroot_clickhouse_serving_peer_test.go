package main

import "testing"

func TestClickHouseServingPeerVerifiesAllReplicatedTablesDuringOneMemberStop(t *testing.T) {
	const member = "coroot-clickhouse-shard-0-1"
	tables := []corootClickHouseTable{
		{Database: "fixture", Name: "events", Engine: "ReplicatedMergeTree"},
		{Database: "fixture", Name: "local", Engine: "MergeTree"},
	}
	healthy := corootClickHouseReplica{
		Database: "fixture", Name: "events", Engine: "ReplicatedMergeTree", Replica: member, KeeperPath: "/fixture/events",
		ReadOnly: "0", SessionExpired: "0", PartsToCheck: "0", DelaySeconds: "0", LostParts: "0",
		ActiveReplicas: 1, TotalReplicas: 2, QueueErrorAbsent: 1, KeeperErrorAbsent: 1,
	}
	if !corootClickHousePeerReplicasWritable(member, tables, []corootClickHouseReplica{healthy}) {
		t.Fatal("the independently verified member must be allowed to serve while its peer is stopped")
	}
	readOnly := healthy
	readOnly.ReadOnly = "1"
	foreign := healthy
	foreign.Replica = "coroot-clickhouse-shard-0-0"
	for _, replicas := range [][]corootClickHouseReplica{{readOnly}, {foreign}, {healthy, healthy}} {
		if corootClickHousePeerReplicasWritable(member, tables, replicas) {
			t.Fatal("a read-only, foreign or duplicated replica cannot prove the surviving member's service")
		}
	}
	tables = append(tables, corootClickHouseTable{Database: "fixture", Name: "metrics", Engine: "ReplicatedMergeTree"})
	if corootClickHousePeerReplicasWritable(member, tables, []corootClickHouseReplica{healthy}) {
		t.Fatal("every replicated table must have current serving proof")
	}
}
