package main

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
	"strings"
)

// Keep task, table, replica and exception text out of the workflow logs.
const corootClickHouseQueueQuery = `
SELECT type AS Kind, toString(count()) AS Pending,
       toString(countIf(is_currently_executing)) AS Executing,
       toString(countIf(not empty(last_exception))) AS Failed,
       max(num_tries) AS Tries, max(num_postponed) AS Postponed,
       toUnixTimestamp(min(create_time)) AS OldestUnix,
       toUnixTimestamp(now()) AS ObservedUnix,
       arraySort(groupUniqArray(8)(toUInt32OrZero(extract(last_exception, '^Code: ([0-9]{1,6})')))) AS ErrorCodes
FROM system.replication_queue
WHERE database NOT IN ('system', 'INFORMATION_SCHEMA', 'information_schema')
GROUP BY type ORDER BY type LIMIT 33
FORMAT JSONEachRow`

type corootClickHouseQueueTask struct {
	Kind         string
	Pending      uint64  `json:",string"`
	Executing    *uint64 `json:",string"`
	Failed       *uint64 `json:",string"`
	Tries        *uint32
	Postponed    *uint32
	OldestUnix   uint32
	ObservedUnix uint32
	ErrorCodes   []uint32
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
		summaries = append(summaries, fmt.Sprintf("%s pending=%d executing=%d failed=%d tries=%d postponed=%d oldestSeconds=%d codes=%v",
			task.Kind, task.Pending, *task.Executing, *task.Failed, *task.Tries, *task.Postponed, task.ObservedUnix-task.OldestUnix, codes))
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
