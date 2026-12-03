package main

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
	"strings"
)

// Classify ClickHouse's postponement messages inside the query. Keep part,
// table, replica, and raw exception text out of the workflow logs.
const corootClickHouseQueueQuery = `
SELECT type AS Kind, toString(count()) AS Pending,
       toString(countIf(is_currently_executing)) AS Executing,
       toString(countIf(not empty(last_exception))) AS Failed,
       max(num_tries) AS Tries, max(num_postponed) AS Postponed,
       toUnixTimestamp(min(create_time)) AS OldestUnix,
       toUnixTimestamp(now()) AS ObservedUnix,
       arraySort(groupUniqArray(8)(toUInt32OrZero(extract(last_exception, '^Code: ([0-9]{1,6})')))) AS ErrorCodes,
       arraySort(groupUniqArray(multiIf(
         empty(postpone_reason), 'NONE',
         position(postpone_reason, 'because source parts size (') > 0, 'PART_SIZE_LIMIT',
         position(postpone_reason, 'merges and mutations are cancelled') > 0, 'MERGES_PAUSED',
         position(postpone_reason, 'merges with TTL are cancelled') > 0, 'TTL_MERGES_PAUSED',
         position(postpone_reason, 'merges with TTL already executing') > 0, 'TTL_POOL_LIMIT',
         position(postpone_reason, 'replicated fetches are cancelled') > 0, 'FETCHES_PAUSED',
         position(postpone_reason, 'fetches already executing, max') > 0, 'FETCH_POOL_LIMIT',
         position(postpone_reason, 'throttled by network settings') > 0, 'FETCH_RATE_LIMIT',
         position(postpone_reason, 'because recently it has failed') > 0, 'RETRY_BACKOFF',
         position(postpone_reason, 'not ready yet (log entry for that part') > 0
           OR position(postpone_reason, 'because it is not disjoint with part') > 0
           OR position(postpone_reason, 'the same part (') > 0
           OR position(postpone_reason, 'is not fetched yet') > 0, 'PART_DEPENDENCY',
         'OTHER'
       ))) AS PostponeReasons
FROM system.replication_queue
WHERE database NOT IN ('system', 'INFORMATION_SCHEMA', 'information_schema')
GROUP BY type ORDER BY type LIMIT 33
FORMAT JSONEachRow`

type corootClickHouseQueueTask struct {
	Kind            string
	Pending         uint64  `json:",string"`
	Executing       *uint64 `json:",string"`
	Failed          *uint64 `json:",string"`
	Tries           *uint32
	Postponed       *uint32
	OldestUnix      uint32
	ObservedUnix    uint32
	ErrorCodes      []uint32
	PostponeReasons []string
}

func (task corootClickHouseQueueTask) verifiedKind() bool {
	switch task.Kind {
	case "GET_PART", "ATTACH_PART", "MERGE_PARTS", "DROP_RANGE", "CLEAR_COLUMN", "CLEAR_INDEX",
		"REPLACE_RANGE", "MUTATE_PART", "ALTER_METADATA":
		return true
	default:
		return false
	}
}

func (task corootClickHouseQueueTask) verifiedPostponeReasons() ([]string, bool) {
	if len(task.PostponeReasons) == 0 || uint64(len(task.PostponeReasons)) > task.Pending {
		return nil, false
	}
	var result []string
	previous := ""
	for _, reason := range task.PostponeReasons {
		if reason <= previous {
			return nil, false
		}
		previous = reason
		switch reason {
		case "NONE":
		case "PART_SIZE_LIMIT", "MERGES_PAUSED", "TTL_MERGES_PAUSED", "TTL_POOL_LIMIT",
			"FETCHES_PAUSED", "FETCH_POOL_LIMIT", "FETCH_RATE_LIMIT", "RETRY_BACKOFF", "PART_DEPENDENCY", "OTHER":
			result = append(result, reason)
		default:
			return nil, false
		}
	}
	return result, true
}

func formatCorootClickHouseQueue(raw []byte) (string, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return "no pending tasks at follow-up", nil
	}
	tasks, err := readClickHouseStorageRows[corootClickHouseQueueTask](raw)
	if err != nil || len(tasks) > 32 {
		return "", errCorootClickHouseStorage
	}
	var summaries []string
	seen := make(map[string]bool, len(tasks))
	for _, task := range tasks {
		if !task.verifiedKind() || seen[task.Kind] || task.Pending == 0 ||
			task.Executing == nil || task.Failed == nil || task.Tries == nil || task.Postponed == nil ||
			*task.Executing > task.Pending || *task.Failed > task.Pending ||
			task.OldestUnix == 0 || task.ObservedUnix < task.OldestUnix ||
			task.ErrorCodes == nil || len(task.ErrorCodes) > 8 {
			return "", errCorootClickHouseStorage
		}
		seen[task.Kind] = true
		var codes []uint32
		for _, code := range task.ErrorCodes {
			if code > 999999 {
				return "", errCorootClickHouseStorage
			}
			if code != 0 {
				codes = append(codes, code)
			}
		}
		reasons, ok := task.verifiedPostponeReasons()
		if !ok {
			return "", errCorootClickHouseStorage
		}
		summaries = append(summaries, fmt.Sprintf("%s pending=%d executing=%d failed=%d tries=%d postponed=%d oldestSeconds=%d codes=%v postponeReasons=%v",
			task.Kind, task.Pending, *task.Executing, *task.Failed, *task.Tries, *task.Postponed, task.ObservedUnix-task.OldestUnix, codes, reasons))
	}
	return strings.Join(summaries, " | "), nil
}

func (c client) corootClickHouseQueueDiagnostics(ctx context.Context, sources corootClickHouseSourceSet, replicas [2][]corootClickHouseReplica) []string {
	for _, rows := range replicas {
		for _, replica := range rows {
			if depth, err := strconv.ParseUint(replica.QueueDepth, 10, 64); err == nil && depth > 0 {
				return c.readCorootClickHouseQueueTasks(ctx, sources)
			}
		}
	}
	return nil
}

func (c client) readCorootClickHouseQueueTasks(ctx context.Context, sources corootClickHouseSourceSet) []string {
	var reports []string
	for ordinal, member := range sources.Members {
		raw, err := c.readCorootClickHouseCatalog(ctx, member, corootClickHouseQueueQuery)
		summary, formatErr := formatCorootClickHouseQueue(raw)
		if err != nil || formatErr != nil {
			summary = "queue diagnostic unverified"
		}
		reports = append(reports, fmt.Sprintf("member %d %s", ordinal, summary))
	}
	return reports
}
