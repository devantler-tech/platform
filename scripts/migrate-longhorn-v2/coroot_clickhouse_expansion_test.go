package main

import (
	"context"
	"encoding/json"
	"testing"
)

func TestClickHouseExpansionUsesObservedDiskHeadroom(t *testing.T) {
	const gib = uint64(1 << 30)
	fixture := func() corootClickHouseMergeHeadroom {
		source, limit, unreserved, disk := uint64(7816840479), uint64(3811783476), uint64(7621330804), uint64(36873879552)
		tasks, capacity := uint64(1), uint64(32)
		return corootClickHouseMergeHeadroom{
			SourceBytes: &source, LimitBytes: &limit, UnreservedBytes: &unreserved, DiskBytes: &disk,
			PoolTasks: &tasks, PoolSize: &capacity, PostponedUnix: 130, ObservedUnix: 131,
		}
	}
	t.Run("minimum sufficient increase", func(t *testing.T) {
		next, err := corootClickHouseExpansionSize(fixture())
		if err != nil || next != 43 {
			t.Fatalf("the observed merge needs 43 GiB, got %d: %v", next, err)
		}
	})
	t.Run("less consumed headroom needs less storage", func(t *testing.T) {
		row := fixture()
		*row.UnreservedBytes, *row.LimitBytes = 10*gib, 5*gib
		next, err := corootClickHouseExpansionSize(row)
		if err != nil || next != 40 {
			t.Fatalf("a smaller increase should use 40 GiB, got %d: %v", next, err)
		}
	})
	t.Run("the fresh production measurement requires 46 GiB", func(t *testing.T) {
		row := fixture()
		*row.LimitBytes, *row.UnreservedBytes, *row.PoolTasks = 2534030705, 5070815232, 0
		next, err := corootClickHouseExpansionSize(row)
		if err != nil || next != 46 {
			t.Fatalf("the observed production minimum is 46 GiB, got %d: %v", next, err)
		}
	})
	for name, alter := range map[string]func(*corootClickHouseMergeHeadroom){
		"wrong capacity":        func(row *corootClickHouseMergeHeadroom) { *row.DiskBytes = 43 * gib },
		"unknown disk headroom": func(row *corootClickHouseMergeHeadroom) { row.UnreservedBytes = nil },
		"headroom is enough":    func(row *corootClickHouseMergeHeadroom) { *row.SourceBytes = 3 * gib },
		"pool limits merges":    func(row *corootClickHouseMergeHeadroom) { *row.LimitBytes = 2 * gib },
		"busy pool":             func(row *corootClickHouseMergeHeadroom) { *row.PoolTasks = *row.PoolSize },
		"stale postpone":        func(row *corootClickHouseMergeHeadroom) { row.ObservedUnix = 175 },
		"beyond reviewed cap":   func(row *corootClickHouseMergeHeadroom) { *row.SourceBytes = 10 * gib },
	} {
		t.Run(name, func(t *testing.T) {
			row := fixture()
			alter(&row)
			if size, err := corootClickHouseExpansionSize(row); err == nil || size != 0 {
				t.Fatalf("unsafe expansion accepted: %d, %v", size, err)
			}
		})
	}
}

func TestClickHouseExpansionPeerWaitAllowsOnlyOneYoungSuccessfulFetch(t *testing.T) {
	const fetch = `{"Kind":"GET_PART","Pending":"1","Executing":"1","Failed":"0","Tries":1,"Postponed":0,"OldestUnix":10,"ObservedUnix":11,"ErrorCodes":[0],"PostponeReasons":["NONE"]}`
	rows, err := readClickHouseStorageRows[corootClickHouseQueueTask]([]byte(fetch))
	if err != nil || len(rows) != 1 {
		t.Fatal("the native task did not decode")
	}
	if !corootClickHousePeerFetchIsTransient(rows[0], 45) {
		t.Fatal("the normal peer fetch did not qualify for a bounded empty-queue recheck")
	}
	for _, tt := range []struct {
		name   string
		change func(*corootClickHouseQueueTask)
	}{
		{name: "more than one task", change: func(row *corootClickHouseQueueTask) { row.Pending++ }},
		{name: "failed fetch", change: func(row *corootClickHouseQueueTask) { failed := uint64(1); row.Failed = &failed }},
		{name: "outside the window", change: func(row *corootClickHouseQueueTask) { row.ObservedUnix = 56 }},
		{name: "postponed", change: func(row *corootClickHouseQueueTask) { row.PostponeReasons = []string{"RETRY_BACKOFF"} }},
		{name: "different work", change: func(row *corootClickHouseQueueTask) { row.Kind = "MERGE_PARTS" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			row := rows[0]
			tt.change(&row)
			if corootClickHousePeerFetchIsTransient(row, 45) {
				t.Fatal("unqualified peer work was accepted as a transient fetch")
			}
		})
	}
}

func TestClickHouseExpansionPlanReadsOnlyThePostponedMember(t *testing.T) {
	t.Parallel()
	const member = "coroot-clickhouse-shard-0-0"
	const peer = "coroot-clickhouse-shard-0-1"
	const queue = `{"Kind":"MERGE_PARTS","Pending":"1","Executing":"0","Failed":"0","Tries":0,"Postponed":41742,"OldestUnix":10,"ObservedUnix":60,"ErrorCodes":[0],"PostponeReasons":["PART_SIZE_LIMIT"]}`
	const fetch = `{"Kind":"GET_PART","Pending":"1","Executing":"1","Failed":"0","Tries":1,"Postponed":0,"OldestUnix":60,"ObservedUnix":60,"ErrorCodes":[0],"PostponeReasons":["NONE"]}`
	const headroom = `{"SourceBytes":"7816840479","LimitBytes":"3811783476","UnreservedBytes":"7621330804","DiskBytes":"36873879552","PoolTasks":"1","PoolSize":"32","PostponedUnix":60,"ObservedUnix":60}`
	sources := corootClickHouseSourceSet{Members: [2]corootClickHouseSource{
		{Pod: benchmarkResource{Name: member, Namespace: corootClickHouseNamespace, UID: "a0000000-0000-0000-0000-000000000001"}},
		{Pod: benchmarkResource{Name: peer, Namespace: corootClickHouseNamespace, UID: "a0000000-0000-0000-0000-000000000002"}},
	}}
	for _, peerState := range []string{"empty", "one brief fetch", "unexpected peer work"} {
		var measured bool
		var peerReads int
		c := client{context: "admin@prod", run: func(_ context.Context, input []byte, program string, args ...string) ([]byte, error) {
			if input != nil || program != "kubectl" || len(args) < 6 || args[2] != "exec" || args[len(args)-2] != "--query" {
				t.Fatal("the plan attempted an unexpected command")
			}
			switch query := args[len(args)-1]; {
			case query == corootClickHouseQueueQuery && args[3] == peer:
				peerReads++
				if peerState == "unexpected peer work" {
					return []byte(queue), nil
				}
				if peerState == "one brief fetch" && peerReads == 1 {
					return []byte(fetch), nil
				}
				return nil, nil
			case query == corootClickHouseQueueQuery:
				return []byte(queue), nil
			case query == corootClickHouseMergeHeadroomQuery && args[3] == member:
				measured = true
				if peerState == "one brief fetch" && peerReads != 2 {
					t.Fatal("the plan measured the source before reading the cleared peer queue")
				}
				return []byte(headroom), nil
			}
			t.Fatal("the plan attempted an unrelated SQL query")
			return nil, nil
		}}
		size, _, err := readCorootClickHouseExpansionPlan(t.Context(), c, sources)
		if peerState == "unexpected peer work" && (err == nil || measured) {
			t.Fatal("the plan advanced with queued work on the peer")
		}
		if peerState != "unexpected peer work" && (err != nil || size != 43 || !measured) {
			t.Fatalf("the exact numeric queue payload was rejected: %d, %v", size, err)
		}
	}
}

func TestClickHouseExpansionPatchesOnlyTheOwnedClaim(t *testing.T) {
	const source = "8650ebba2feb3b7554450b2b07d7b9eafc957279"
	const name = "data-coroot-clickhouse-shard-0-0"
	const uid = "a0000000-0000-0000-0000-000000000001"
	const pvUID = "a0000000-0000-0000-0000-000000000002"
	record := corootClickHouseExpansionRecord{
		Run: "47149061972", Source: source, Scope: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		ClaimUID: uid, PVUID: pvUID, Handle: "123", SizeGiB: 43,
	}
	claim := object{"metadata": object{"name": name, "uid": uid, "resourceVersion": "23", "annotations": object{"current-controller": "preserved"}}}
	var patched bool
	c := client{context: "admin@prod", run: func(_ context.Context, input []byte, program string, args ...string) ([]byte, error) {
		if program == "git" {
			return []byte(source + "\trefs/heads/main\n"), nil
		}
		if program != "kubectl" || len(args) < 6 || args[2] != "patch" || args[3] != "persistentvolumeclaim" || args[4] != name {
			t.Fatal("the request targeted a different object")
		}
		var ops []object
		if err := json.Unmarshal(input, &ops); err != nil || len(ops) != 5 ||
			ops[0]["path"] != "/metadata/uid" || ops[0]["value"] != uid ||
			ops[1]["path"] != "/metadata/resourceVersion" || ops[1]["value"] != "23" ||
			ops[2]["op"] != "test" || ops[2]["path"] != "/spec/resources/requests/storage" || ops[2]["value"] != "35Gi" ||
			ops[3]["op"] != "add" || ops[3]["path"] != corootClickHouseExpandAnnotationPath ||
			ops[4]["op"] != "replace" || ops[4]["path"] != "/spec/resources/requests/storage" || ops[4]["value"] != "43Gi" {
			t.Fatal("the request changed fields outside the single guarded expansion")
		}
		raw, _ := ops[3]["value"].(string)
		volume := providerVolumeClaim{ClaimUID: uid, PVUID: pvUID, Handle: "123", RequestedBytes: 43 * recoveryGiB}
		if corootClickHouseRecordedExpansion(raw, volume, 0) != 43 ||
			corootClickHouseRecordedExpansion(raw, volume, 1) != 0 {
			t.Fatal("the durable request failed its member identity check")
		}
		volume.Handle = "456"
		if corootClickHouseRecordedExpansion(raw, volume, 0) != 0 {
			t.Fatal("an unrelated provider volume adopted the expansion record")
		}
		patched = true
		return nil, nil
	}}
	if err := requestCorootClickHouseExpansion(t.Context(), c, source, claim, record); err != nil || !patched {
		t.Fatalf("the exact expansion was not recorded: %v", err)
	}
}
