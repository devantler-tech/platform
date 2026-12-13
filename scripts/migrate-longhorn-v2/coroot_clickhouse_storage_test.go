package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestCorootClickHouseStorageEvidenceJoinsBothReplicas(t *testing.T) {
	const tables = `{"Database":"app","Name":"traces","Engine":"ReplicatedMergeTree"}
{"Database":"app","Name":"local_history","Engine":"MergeTree"}
{"Database":"app","Name":"report","Engine":"View"}`
	tableRows, err := readClickHouseStorageRows[corootClickHouseTable]([]byte(tables))
	if err != nil {
		t.Fatal(err)
	}
	replica := corootClickHouseReplica{
		Database: "app", Name: "traces", Engine: "ReplicatedMergeTree", Replica: "coroot-clickhouse-shard-0-0",
		KeeperPath: "/test/shard/traces", ReadOnly: "0", SessionExpired: "0", PartsToCheck: "0", LostParts: "0",
		ActiveReplicas: 2, TotalReplicas: 2, DelaySeconds: "0", QueueErrorAbsent: 1, KeeperErrorAbsent: 1,
	}
	other := replica
	other.Replica = "coroot-clickhouse-shard-0-1"
	other.DelaySeconds = "62"
	members := [2]string{replica.Replica, other.Replica}
	before := [2][]corootClickHouseTable{tableRows, tableRows}
	reports := [2][]corootClickHouseReplica{{replica}, {other}}
	got, err := classifyCorootClickHouseStorage(members, before, reports)
	if err != nil || got != (corootClickHouseStorageSummary{Tables: 3, Replicated: 1, Local: 1, Views: 1, MaxReplicaDelaySeconds: 62}) {
		t.Fatalf("matched data: got %+v, %v", got, err)
	}
	for _, test := range []struct {
		reason string
		change func(*corootClickHouseReplica)
	}{
		{"Keeper paths", func(r *corootClickHouseReplica) { r.KeeperPath = "/different/table" }},
		{"replica identity", func(r *corootClickHouseReplica) { r.Replica = replica.Replica }},
		{"active replicas", func(r *corootClickHouseReplica) { r.ActiveReplicas = 1 }},
		{"total replicas", func(r *corootClickHouseReplica) { r.TotalReplicas = 3 }},
		{"read-only replica", func(r *corootClickHouseReplica) { r.ReadOnly = "1" }},
		{"Keeper session", func(r *corootClickHouseReplica) { r.SessionExpired = "1" }},
		{"parts pending verification", func(r *corootClickHouseReplica) { r.PartsToCheck = "" }},
		{"zero lost parts are unverified", func(r *corootClickHouseReplica) { r.LostParts = "" }},
		{"zero lost parts are unverified", func(r *corootClickHouseReplica) { r.LostParts = "1" }},
		{"replica delay observation", func(r *corootClickHouseReplica) { r.DelaySeconds = "unknown" }},
		{"replication queue exception", func(r *corootClickHouseReplica) { r.QueueErrorAbsent = 0 }},
		{"Keeper exception", func(r *corootClickHouseReplica) { r.KeeperErrorAbsent = 0 }},
	} {
		candidate := other
		test.change(&candidate)
		reports[1] = []corootClickHouseReplica{candidate}
		_, err := classifyCorootClickHouseStorage(members, before, reports)
		if !errors.Is(err, errCorootClickHouseStorage) || !strings.Contains(err.Error(), test.reason) ||
			strings.Contains(err.Error(), candidate.Name) || strings.Contains(err.Error(), candidate.KeeperPath) {
			t.Fatalf("expected the sanitized %q signal: %v", test.reason, err)
		}
	}
	reports[1] = []corootClickHouseReplica{other}
	encoded, err := json.Marshal(struct {
		corootClickHouseReplica
		QueueErrorAbsent int
		QueueErrorCode   uint32
	}{corootClickHouseReplica: other, QueueErrorCode: 999})
	if err != nil {
		t.Fatal(err)
	}
	reports[1], err = readClickHouseStorageRows[corootClickHouseReplica](encoded)
	if err != nil {
		t.Fatalf("numeric queue exception could not be decoded: %v", err)
	}
	if _, err := classifyCorootClickHouseStorage(members, before, reports); !errors.Is(err, errCorootClickHouseStorage) ||
		!strings.Contains(err.Error(), "replication queue exception (ClickHouse code 999)") || strings.Contains(err.Error(), replica.KeeperPath) {
		t.Fatalf("expected a failed gate with only the numeric queue exception: %v", err)
	}
	reports[1] = []corootClickHouseReplica{other}
	before[1] = tableRows[:2]
	if _, err := classifyCorootClickHouseStorage(members, before, reports); !errors.Is(err, errCorootClickHouseStorage) ||
		!strings.Contains(err.Error(), "table catalogs differ") || strings.Contains(err.Error(), "local_history") {
		t.Fatalf("the rejection should identify only the catalog mismatch: %v", err)
	}
}

func TestCorootClickHouseStorageRejectsUnreadableRows(t *testing.T) {
	const absent = `{"Database":"app","Name":"traces","Engine":"ReplicatedMergeTree"}`
	for _, raw := range []string{"", absent + "{}", absent + "\nnull", absent + "\n{", absent[:len(absent)-1] + `,"extra":11}`} {
		if _, err := readClickHouseStorageRows[corootClickHouseTable]([]byte(raw)); err == nil {
			t.Errorf("unreadable rows were accepted: %q", raw)
		}
	}
	encoded, err := json.Marshal(corootClickHouseTable{Database: "app", Name: "traces", Engine: "ReplicatedMergeTree"})
	if err != nil {
		t.Fatal(err)
	}
	if rows, err := readClickHouseStorageRows[corootClickHouseTable](encoded); err != nil || len(rows) != 1 {
		t.Fatalf("single row failed: %v", err)
	}
}

func TestCorootClickHouseRequiresCurrentProgressAfterRetainedKeeperError(t *testing.T) {
	first := corootClickHouseReplica{
		Database: "app", Name: "events", Engine: "ReplicatedMergeTree", Replica: "member-0",
		KeeperPath: "/app/events", ReadOnly: "0", SessionExpired: "0", PartsToCheck: "0",
		ActiveReplicas: 2, TotalReplicas: 2, DelaySeconds: "0", KeeperErrorAbsent: 1,
		QueueErrorCode: 999, QueueDepth: "0", FutureParts: "0", LostParts: "0",
		LastQueueUpdateUnix: 200, LogMaximum: 51, LogPointer: 52,
		keeperError: corootClickHouseKeeperError{LastErrorUnix: 199, ReadAtUnix: 201},
	}
	second := first
	second.Replica, second.QueueErrorAbsent, second.QueueErrorCode = "member-1", 1, 0
	members := [2]string{first.Replica, second.Replica}
	table := corootClickHouseTable{Database: first.Database, Name: first.Name, Engine: first.Engine}
	catalogs := [2][]corootClickHouseTable{{table}, {table}}
	for _, tt := range []struct {
		name   string
		change func(*corootClickHouseReplica)
		pass   bool
		reason string
	}{
		{name: "queue caught up after recorded error", change: func(*corootClickHouseReplica) {}, pass: true},
		{name: "no server error observation", change: func(r *corootClickHouseReplica) { r.keeperError.LastErrorUnix = 0 }, reason: "local Keeper error time unavailable"},
		{name: "same-second error", change: func(r *corootClickHouseReplica) { r.keeperError.LastErrorUnix = 200 }, reason: "no observed queue update after the Keeper error"},
		{name: "newer error", change: func(r *corootClickHouseReplica) { r.keeperError.LastErrorUnix = 201 }},
		{name: "update after observation", change: func(r *corootClickHouseReplica) { r.LastQueueUpdateUnix = 202 }},
		{name: "unread log entry", change: func(r *corootClickHouseReplica) { r.LogMaximum++ }, reason: "replication log and queue pointer disagree"},
		{name: "absent log progress", change: func(r *corootClickHouseReplica) { r.LogMaximum, r.LogPointer = 0, 0 }},
		{name: "queued work", change: func(r *corootClickHouseReplica) { r.QueueDepth = "1" }, reason: "replication work remains queued"},
		{name: "future parts", change: func(r *corootClickHouseReplica) { r.FutureParts = "1" }, reason: "future parts remain"},
		{name: "missing parts signal", change: func(r *corootClickHouseReplica) { r.LostParts = "" }},
		{name: "data loss", change: func(r *corootClickHouseReplica) { r.LostParts = "1" }, reason: "zero lost parts are unverified"},
		{name: "replica lag", change: func(r *corootClickHouseReplica) { r.DelaySeconds = "1" }, reason: "zero replica lag is unverified"},
		{name: "other error", change: func(r *corootClickHouseReplica) { r.QueueErrorCode = 123 }},
		{name: "contradictory status", change: func(r *corootClickHouseReplica) { r.QueueErrorAbsent = 1 }},
		{name: "unhealthy current Keeper", change: func(r *corootClickHouseReplica) { r.KeeperErrorAbsent = 0 }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			observed := first
			tt.change(&observed)
			_, err := classifyCorootClickHouseStorage(members, catalogs, [2][]corootClickHouseReplica{{observed}, {second}})
			if (err == nil) != tt.pass {
				t.Fatalf("unexpected replication proof result: %v", err)
			}
			if tt.reason != "" && (err == nil || !strings.Contains(err.Error(), tt.reason) ||
				strings.Contains(err.Error(), observed.KeeperPath) || strings.Contains(err.Error(), observed.Name)) {
				t.Fatalf("missing sanitized hold reason %q: %v", tt.reason, err)
			}
		})
	}
}

func TestCorootClickHouseQuietQueueRequiresTwoCurrentKeeperReads(t *testing.T) {
	first := corootClickHouseReplica{
		Database: "app", Name: "events", Engine: "ReplicatedMergeTree", Replica: "member-0",
		KeeperPath: "/app/events", ReadOnly: "0", SessionExpired: "0", PartsToCheck: "0",
		ActiveReplicas: 2, TotalReplicas: 2, ActiveReplicaNames: []string{"member-0", "member-1"},
		DelaySeconds: "0", KeeperErrorAbsent: 1, QueueErrorCode: 999,
		QueueDepth: "0", FutureParts: "0", LostParts: "0", LastQueueUpdateUnix: 96,
		LogMaximum: 51, LogPointer: 52, KeeperReadAtUnix: 101,
		keeperError: corootClickHouseKeeperError{LastErrorUnix: 100, ReadAtUnix: 102},
	}
	members := [2]string{"member-0", "member-1"}
	for _, tt := range []struct {
		name   string
		change func(*corootClickHouseReplica)
		pass   bool
	}{
		{name: "unchanged quiet table", change: func(*corootClickHouseReplica) {}, pass: true},
		{name: "outdated sample", change: func(r *corootClickHouseReplica) { r.KeeperReadAtUnix = 101 }},
		{name: "newer local failure", change: func(r *corootClickHouseReplica) { r.keeperError.LastErrorUnix = 103 }},
		{name: "failure in Keeper read", change: func(r *corootClickHouseReplica) { r.KeeperErrorAbsent = 0 }},
		{name: "wrong active peers", change: func(r *corootClickHouseReplica) { r.ActiveReplicaNames = []string{"member-0", "foreign"} }},
		{name: "duplicate active peer", change: func(r *corootClickHouseReplica) { r.ActiveReplicaNames = []string{"member-0", "member-0"} }},
		{name: "different Keeper path", change: func(r *corootClickHouseReplica) { r.KeeperPath += "/foreign" }},
		{name: "current queue work", change: func(r *corootClickHouseReplica) { r.QueueDepth = "1" }},
		{name: "unread log", change: func(r *corootClickHouseReplica) { r.LogMaximum++ }},
		{name: "cursor changed", change: func(r *corootClickHouseReplica) { r.LogMaximum++; r.LogPointer++ }},
		{name: "expired session", change: func(r *corootClickHouseReplica) { r.SessionExpired = "1" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			after := first
			after.KeeperReadAtUnix, after.keeperError.ReadAtUnix = 103, 104
			tt.change(&after)
			if after.queueHoldReason() == "" {
				t.Fatal("one observation must not qualify stale queue state")
			}
			after.quietKeeperHold = quietClickHouseKeeperHold(first, after, members, "")
			after.quietKeeperRead = after.quietKeeperHold == ""
			if (after.queueHoldReason() == "") != tt.pass {
				t.Fatalf("unexpected quiet Keeper proof: %q", after.queueHoldReason())
			}
		})
	}
}

func TestCorootClickHouseZeroLogIndexNeedsCurrentCursorEvidence(t *testing.T) {
	members := [2]string{"member-0", "member-1"}
	base := corootClickHouseReplica{
		Database: "app", Name: "idle", Engine: "ReplicatedMergeTree", Replica: members[0],
		KeeperPath: "/app/idle", ReadOnly: "0", SessionExpired: "0", PartsToCheck: "0",
		ActiveReplicas: 2, TotalReplicas: 2, ActiveReplicaNames: members[:],
		DelaySeconds: "0", KeeperErrorAbsent: 1, QueueErrorCode: 999,
		QueueDepth: "0", FutureParts: "0", LostParts: "0", LastQueueUpdateUnix: 96, KeeperReadAtUnix: 101,
		keeperError: corootClickHouseKeeperError{LastErrorUnix: 100, ReadAtUnix: 102},
	}
	empty := corootClickHouseEmptyLog{Created: 42, Changed: 47}
	for _, trial := range []struct {
		name        string
		pointer     uint64
		first, last corootClickHouseEmptyLog
		pass        bool
	}{
		{name: "first entry consumed", pointer: 1, pass: true},
		{name: "both samples prove the same empty log", first: empty, last: empty, pass: true},
		{name: "both cursors zero with no Keeper evidence"},
		{name: "only one empty log sample", last: empty},
		{name: "log changed between samples", first: empty, last: corootClickHouseEmptyLog{Created: 42, Changed: 48}},
		{name: "cursor cannot match maximum", pointer: 2},
	} {
		t.Run(trial.name, func(t *testing.T) {
			before, after := base, base
			before.LogPointer, after.LogPointer = trial.pointer, trial.pointer
			before.emptyKeeperLog, after.emptyKeeperLog = trial.first, trial.last
			after.KeeperReadAtUnix, after.keeperError.ReadAtUnix = 103, 104
			after.quietKeeperHold = quietClickHouseKeeperHold(before, after, members, "")
			after.quietKeeperRead = after.quietKeeperHold == ""
			if accepted := after.queueHoldReason() == ""; accepted != trial.pass {
				t.Fatalf("zero-index proof accepted = %v, want %v (%s)", accepted, trial.pass, after.queueHoldReason())
			}
		})
	}
}

func TestCorootClickHouseQuietQueueRechecksTheErrorLedger(t *testing.T) {
	members := [2]string{corootClickHouseController + "-0", corootClickHouseController + "-1"}
	member := corootClickHouseSource{Pod: benchmarkResource{
		Name: members[0], Namespace: corootClickHouseNamespace, UID: "a61cc896-ab5f-498f-b1fc-b55febb32b66",
	}}
	replica := corootClickHouseReplica{
		Database: "app", Name: "events", Engine: "ReplicatedMergeTree", Replica: members[0],
		KeeperPath: "/app/events", ReadOnly: "0", SessionExpired: "0", PartsToCheck: "0",
		ActiveReplicas: 2, TotalReplicas: 2, ActiveReplicaNames: members[:], DelaySeconds: "0",
		KeeperErrorAbsent: 1, QueueErrorCode: 999, QueueDepth: "0", FutureParts: "0", LostParts: "0",
		LastQueueUpdateUnix: 96, LogMaximum: 51, LogPointer: 52, KeeperReadAtUnix: 101,
	}
	queries := []string{corootClickHouseReplicasQuery, corootClickHouseKeeperErrorQuery,
		corootClickHouseReplicasQuery, corootClickHouseKeeperErrorQuery}
	for _, newerError := range []bool{false, true} {
		var reads int
		c := client{context: "admin@prod", run: func(_ context.Context, _ []byte, program string, args ...string) ([]byte, error) {
			if reads >= len(queries) || program != "kubectl" || args[2] != "exec" || args[3] != member.Pod.Name ||
				!slices.Contains(args, "--readonly=1") || args[len(args)-1] != queries[reads] {
				t.Fatal("expected scoped read-only SQL with an error-ledger read after each snapshot")
			}
			reads++
			switch reads {
			case 1:
				return json.Marshal(replica)
			case 2:
				return json.Marshal(corootClickHouseKeeperError{LastErrorUnix: 100, ReadAtUnix: 102})
			case 3:
				snapshot := replica
				snapshot.KeeperReadAtUnix = 103
				return json.Marshal(snapshot)
			case 4:
				ledger := corootClickHouseKeeperError{LastErrorUnix: 100, ReadAtUnix: 104}
				if newerError {
					ledger.LastErrorUnix = 104
				}
				return json.Marshal(ledger)
			}
			panic("unreachable SQL query")
		}}
		rows, err := c.readCorootClickHouseReplicas(t.Context(), member, members, "")
		if err != nil || len(rows) != 1 || reads != len(queries) {
			t.Fatalf("the replica reader did not complete both observations: %v", err)
		}
		if (rows[0].queueHoldReason() != "") != newerError {
			t.Fatal("the last error ledger must decide whether the quiet proof qualifies")
		}
		if newerError && !strings.Contains(rows[0].queueHoldReason(), "local Keeper error changed between samples") {
			t.Fatal("the refusal must identify the changed local error ledger")
		}
		report := quietClickHouseHoldSummary([2][]corootClickHouseReplica{rows, rows})
		if newerError && (!strings.Contains(report, "member 0, 1 tables") || !strings.Contains(report, "member 1, 1 tables") ||
			strings.Contains(report, replica.Name) || strings.Contains(report, replica.KeeperPath)) {
			t.Fatalf("the refusal should count both members without exposing database details: %q", report)
		}
		if !newerError && report != "" {
			t.Fatalf("a successful proof produced a refusal: %q", report)
		}
	}
}

func TestCorootClickHouseRechecksWorkQueuedAfterTheKeeperError(t *testing.T) {
	members := [2]string{corootClickHouseController + "-0", corootClickHouseController + "-1"}
	member := corootClickHouseSource{Pod: benchmarkResource{
		Name: members[0], Namespace: corootClickHouseNamespace, UID: "a61cc896-ab5f-498f-b1fc-b55febb32b66",
	}}
	for _, trial := range []struct {
		name      string
		drains    bool
		snapshots int
	}{
		{name: "the observed work drains", drains: true, snapshots: 2},
		{name: "the observed work does not drain", snapshots: 4},
	} {
		t.Run(trial.name, func(t *testing.T) {
			reads := 0
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if data != nil || program != "kubectl" || args[2] != "exec" || args[3] != member.Pod.Name ||
					!slices.Contains(args, "--readonly=1") || reads >= 2*trial.snapshots {
					t.Fatal("expected only bounded read-only SQL on the original member")
				}
				snapshot := reads / 2
				reads++
				observed := uint64(112 + 2*snapshot)
				sql := args[len(args)-1]
				if reads%2 == 0 && sql == corootClickHouseKeeperErrorQuery {
					return json.Marshal(corootClickHouseKeeperError{LastErrorUnix: 100, ReadAtUnix: observed + 1, Count: 1})
				}
				if reads%2 == 1 && sql == corootClickHouseReplicasQuery {
					row := corootClickHouseReplica{
						Database: "app", Name: "events", Engine: "ReplicatedMergeTree", Replica: members[0],
						KeeperPath: "/app/events", ReadOnly: "0", SessionExpired: "0", PartsToCheck: "0",
						ActiveReplicas: 2, TotalReplicas: 2, ActiveReplicaNames: members[:], DelaySeconds: "0",
						KeeperErrorAbsent: 1, QueueErrorCode: 999, QueueDepth: "1", FutureParts: "0", LostParts: "0",
						LastQueueUpdateUnix: 110, LogMaximum: 51, LogPointer: 52, KeeperReadAtUnix: observed,
					}
					if trial.drains && snapshot > 0 {
						row.QueueDepth = "0"
					}
					return json.Marshal(row)
				}
				t.Fatalf("unexpected query %d in a replica snapshot", reads)
				return nil, nil
			}}
			rows, err := c.readCorootClickHouseReplicas(t.Context(), member, members, "")
			if err != nil || len(rows) != 1 {
				t.Fatalf("could not read the original replica: %v", err)
			}
			if accepted := rows[0].queueHoldReason() == ""; accepted != trial.drains || reads != 2*trial.snapshots {
				t.Fatalf("accepted = %v after %d queries, want %v after %d queries", accepted, reads, trial.drains, 2*trial.snapshots)
			}
		})
	}
}

func TestCorootClickHouseEmptyKeeperChecksBothSnapshots(t *testing.T) {
	members := [2]string{corootClickHouseController + "-0", corootClickHouseController + "-1"}
	member := corootClickHouseSource{Pod: benchmarkResource{
		Name: members[0], Namespace: corootClickHouseNamespace, UID: "a61cc896-ab5f-498f-b1fc-b55febb32b66",
	}}
	replica := corootClickHouseReplica{
		Database: "app", Name: "idle", Engine: "ReplicatedMergeTree", Replica: members[0], KeeperPath: "/app/idle",
		ReadOnly: "0", SessionExpired: "0", PartsToCheck: "0", ActiveReplicas: 2, TotalReplicas: 2,
		ActiveReplicaNames: members[:], DelaySeconds: "0", KeeperErrorAbsent: 1, QueueErrorCode: 999,
		QueueDepth: "0", FutureParts: "0", LostParts: "0", LastQueueUpdateUnix: 96, KeeperReadAtUnix: 101,
	}
	queries := []string{corootClickHouseReplicasQuery, corootClickHouseKeeperLogQuery, corootClickHouseKeeperErrorQuery,
		corootClickHouseReplicasQuery, corootClickHouseKeeperLogQuery, corootClickHouseKeeperErrorQuery}
	for _, trial := range []struct {
		name        string
		secondLog   string
		pass        bool
		invalidNode bool
	}{
		{name: "both logs are empty and unchanged", secondLog: `{"KeeperPath":"/app/idle","Children":0,"Created":"42","Changed":"47"}`, pass: true},
		{name: "child appeared", secondLog: `{"KeeperPath":"/app/idle","Children":1,"Created":"42","Changed":"48"}`},
		{name: "foreign log node", secondLog: `{"KeeperPath":"/unrelated/table","Children":0,"Created":"42","Changed":"47"}`, invalidNode: true},
	} {
		t.Run(trial.name, func(t *testing.T) {
			reads := 0
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if reads >= len(queries) || data != nil || program != "kubectl" || args[2] != "exec" ||
					args[3] != member.Pod.Name || !slices.Contains(args, "--readonly=1") || args[len(args)-1] != queries[reads] {
					t.Fatal("expected a read-only replica snapshot, exact Keeper log and local ledger")
				}
				query := queries[reads]
				reads++
				switch query {
				case corootClickHouseReplicasQuery:
					sample := replica
					if reads > 1 {
						sample.KeeperReadAtUnix = 103
					}
					return json.Marshal(sample)
				case corootClickHouseKeeperLogQuery:
					if !slices.Contains(args, "--param_keeper_roots=['/app/idle']") {
						t.Fatal("the log query must bind only the path reported for this replica")
					}
					if reads == 2 {
						return []byte(`{"KeeperPath":"/app/idle","Children":0,"Created":"42","Changed":"47"}`), nil
					}
					return []byte(trial.secondLog), nil
				default:
					readAt := uint64(102)
					if reads > 3 {
						readAt = 104
					}
					return json.Marshal(corootClickHouseKeeperError{LastErrorUnix: 100, ReadAtUnix: readAt})
				}
			}}
			rows, err := c.readCorootClickHouseReplicas(t.Context(), member, members, "")
			if trial.invalidNode {
				if err == nil || strings.Contains(err.Error(), "/unrelated/table") || reads != 5 {
					t.Fatalf("the unverified Keeper response must be held without exposing paths: %v", err)
				}
				return
			}
			if err != nil || len(rows) != 1 || reads != len(queries) || (rows[0].queueHoldReason() == "") != trial.pass {
				t.Fatalf("unexpected two-sample empty log verdict: %v", err)
			}
		})
	}
}

func TestCorootClickHouseMergeHeadroomRejectsIncompleteEvidence(t *testing.T) {
	const valid = `{"SourceBytes":"9663676416","LimitBytes":"6442450944","UnreservedBytes":"12884901888","DiskBytes":"37580963840","PoolTasks":"2","PoolSize":"32","PostponedUnix":202,"ObservedUnix":205}`
	report, err := formatCorootClickHouseMergeHeadroom([]byte(valid))
	if err != nil || !strings.Contains(report, "sourceApproxBytes=9663676416 limitApproxBytes=6442450944 unreservedBytes=12884901888") ||
		!strings.Contains(report, "poolTasks=2 poolSize=32 sampledPostponeAgeSeconds=3") {
		t.Fatalf("expected bounded numeric evidence: %q, %v", report, err)
	}
	for _, bad := range []string{
		strings.Replace(valid, `"9663676416"`, `null`, 1),
		strings.Replace(valid, `"6442450944"`, `"9999999999"`, 1),
		strings.Replace(valid, `"12884901888"`, `"47580963840"`, 1),
		strings.Replace(valid, `"32"`, `"1"`, 1),
		strings.Replace(valid, `"PostponedUnix":202`, `"PostponedUnix":206`, 1),
		strings.Replace(valid, `"UnreservedBytes"`, `"SourcePath"`, 1),
		strings.Repeat(valid+"\n", 17),
	} {
		if report, err := formatCorootClickHouseMergeHeadroom([]byte(bad)); err == nil || report != "" {
			t.Fatalf("incomplete or contradictory source evidence was formatted: %q, %v", report, err)
		}
	}
}

func TestCorootClickHouseCatalogUsesOnlyFixedReadOnlyQueries(t *testing.T) {
	pod := benchmarkResource{
		Name: corootClickHouseController + "-0", Namespace: corootClickHouseNamespace,
		UID: "e9d399c5-9614-41c0-bc1a-e07fb34bce02",
	}
	member := corootClickHouseSource{Pod: pod}
	calls := 0
	c := client{context: "admin@prod", run: func(_ context.Context, input []byte, program string, args ...string) ([]byte, error) {
		calls++
		if input != nil || program != "kubectl" || !slices.Contains(args, "--readonly=1") ||
			!slices.Contains(args, "--host=127.0.0.1") || !slices.Contains(args, "--container="+corootClickHouseContainer) ||
			!slices.Contains(args, "--namespace="+corootClickHouseNamespace) ||
			!slices.Contains(args, member.Pod.Name) ||
			!slices.Contains(args, "/usr/bin/clickhouse") || slices.Contains(args, "--password") {
			t.Fatalf("an unrecognized or unbound catalog command ran: %s %v", program, args)
		}
		return []byte("fixture"), nil
	}}
	for _, query := range []string{corootClickHouseTablesQuery, corootClickHouseReplicasQuery, corootClickHouseKeeperErrorQuery, corootClickHouseMergeHeadroomQuery} {
		if raw, err := c.readCorootClickHouseCatalog(t.Context(), member, query); err != nil || string(raw) != "fixture" {
			t.Fatalf("fixed catalog query refused: %v", err)
		}
	}
	if _, err := c.readCorootClickHouseCatalog(t.Context(), member, "SELECT version()"); err == nil {
		t.Fatal("an undeclared query was accepted")
	}
	member.Pod.Name = "other-app-0"
	if _, err := c.readCorootClickHouseCatalog(t.Context(), member, corootClickHouseTablesQuery); err == nil {
		t.Fatal("an unrelated pod was accepted")
	}
	if calls != 4 {
		t.Fatalf("the command runner observed %d calls, want four fixed queries", calls)
	}
}

func TestCorootClickHouseSnapshotBindsTheRunningProcess(t *testing.T) {
	status := object{
		"name": corootClickHouseContainer, "ready": true, "imageID": corootClickHouseImage,
		"containerID":  "containerd://1111111111111111111111111111111111111111111111111111111111111111",
		"restartCount": float64(2),
		"state":        object{"running": object{"startedAt": "2026-11-28T01:05:00Z"}},
	}
	pod := object{"status": object{"containerStatuses": []any{status}}}
	original, ok := corootClickHouseContainerProcess(pod)
	if !ok || original.Restarts != 2 {
		t.Fatal("the current ready process was not bound")
	}
	before := corootClickHouseSourceSet{Members: [2]corootClickHouseSource{{Process: original}}}
	status["containerID"] = "containerd://aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	status["restartCount"] = float64(3)
	valueObject(status, "state", "running")["startedAt"] = "2026-11-28T01:05:43Z"
	restarted, ok := corootClickHouseContainerProcess(pod)
	after := corootClickHouseSourceSet{Members: [2]corootClickHouseSource{{Process: restarted}}}
	if !ok || before == after {
		t.Fatal("a replacement process could satisfy the original source snapshot")
	}
	delete(status, "containerID")
	if _, ok := corootClickHouseContainerProcess(pod); ok {
		t.Fatal("a source without its running container identity was accepted")
	}
}

func TestCorootClickHouseSourceRequiresRetainedPV(t *testing.T) {
	const (
		podUID   = "11111111-1111-4111-8111-111111111111"
		claimUID = "22222222-2222-4222-8222-222222222222"
		pvUID    = "33333333-3333-4333-8333-333333333333"
		node     = "storage-worker"
		revision = "rendered-revision"
	)
	controller := benchmarkResource{Name: corootClickHouseController, Namespace: corootClickHouseNamespace, UID: "44444444-4444-4444-8444-444444444444"}
	member, pvName := controller.Name+"-0", "pvc-"+claimUID
	claimName := "data-" + member
	pod := object{"apiVersion": "v1", "kind": "Pod",
		"metadata": object{"name": member, "namespace": controller.Namespace, "uid": podUID, "resourceVersion": "1",
			"labels": object{"controller-revision-hash": revision}, "ownerReferences": []any{
				object{"apiVersion": "apps/v1", "kind": "StatefulSet", "name": controller.Name, "uid": controller.UID, "controller": true},
			}},
		"spec": object{"nodeName": node, "volumes": []any{object{"name": "data", "persistentVolumeClaim": object{"claimName": claimName}}},
			"containers": []any{object{"name": corootClickHouseContainer, "volumeMounts": []any{object{"name": "data", "mountPath": "/var/lib/clickhouse"}}}}},
		"status": object{"phase": "Running", "conditions": []any{object{"type": "Ready", "status": "True"}},
			"containerStatuses": []any{object{"name": corootClickHouseContainer, "ready": true, "imageID": corootClickHouseImage,
				"containerID": "containerd://1111111111111111111111111111111111111111111111111111111111111111", "restartCount": float64(0),
				"state": object{"running": object{"startedAt": "2026-11-28T01:05:00Z"}}}}},
	}
	claim := object{"apiVersion": "v1", "kind": "PersistentVolumeClaim",
		"metadata": object{"name": claimName, "namespace": controller.Namespace, "uid": claimUID, "resourceVersion": "1"},
		"spec": object{"volumeName": pvName, "storageClassName": "hcloud", "volumeMode": "Filesystem", "accessModes": []any{"ReadWriteOnce"},
			"resources": object{"requests": object{"storage": "20Gi"}}},
		"status": object{"phase": "Bound", "capacity": object{"storage": "35Gi"}}}
	pv := object{"apiVersion": "v1", "kind": "PersistentVolume",
		"metadata": object{"name": pvName, "uid": pvUID, "resourceVersion": "1"},
		"spec": object{"storageClassName": "hcloud", "volumeMode": "Filesystem", "accessModes": []any{"ReadWriteOnce"},
			"capacity": object{"storage": "35Gi"}, "csi": object{"driver": hetznerCSIDriver, "volumeHandle": "1234"},
			"claimRef": object{"namespace": controller.Namespace, "name": claimName, "uid": claimUID}},
		"status": object{"phase": "Bound"}}
	attachment := object{"apiVersion": "storage.k8s.io/v1", "kind": "VolumeAttachment",
		"metadata": object{"name": "csi-attached-1234", "uid": "55555555-5555-4555-8555-555555555555", "resourceVersion": "1"},
		"spec":     object{"source": object{"persistentVolumeName": pvName}, "attacher": hetznerCSIDriver, "nodeName": node},
		"status":   object{"attached": true}}
	resources := map[string]object{"pod": pod, "persistentvolumeclaim": claim, "persistentvolume": pv}
	c := client{context: "admin@prod", run: func(_ context.Context, input []byte, program string, args ...string) ([]byte, error) {
		if input != nil || program != "kubectl" || len(args) < 5 || args[2] != "get" || resources[args[3]] == nil {
			t.Fatalf("unexpected native read: %s %v", program, args)
		}
		return json.Marshal(resources[args[3]])
	}}
	for _, policy := range []string{"Retain", "Delete", ""} {
		valueObject(pv, "spec")["persistentVolumeReclaimPolicy"] = policy
		_, err := readCorootClickHouseSource(t.Context(), c, controller, revision, 0, []object{attachment})
		if (err == nil) != (policy == "Retain") {
			t.Errorf("policy %q: got %v, want success only for Retain", policy, err)
		}
	}
}
