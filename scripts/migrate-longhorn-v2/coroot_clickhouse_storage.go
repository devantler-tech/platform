package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
)

const (
	corootClickHouseMaxRows       = 2048
	corootClickHouseMaxBytes      = 1024 * 1024
	clickHouseKeeperExceptionCode = 999
)

var errCorootClickHouseStorage = errors.New("the Coroot ClickHouse storage or replication evidence is unverified")

type corootClickHouseTable struct {
	Database string
	Name     string
	Engine   string
}

type corootClickHouseReplica struct {
	Database, Name, Engine, Replica, KeeperPath          string
	ReadOnly, SessionExpired, PartsToCheck, DelaySeconds string
	QueueDepth, FutureParts, LostParts                   string
	ActiveReplicas, TotalReplicas                        int
	QueueErrorAbsent, KeeperErrorAbsent                  int
	QueueErrorCode                                       uint32
	LastQueueUpdateUnix                                  uint64
	KeeperReadAtUnix                                     uint64
	ActiveReplicaNames                                   []string
	LogMaximum                                           uint64 `json:",string"`
	LogPointer                                           uint64 `json:",string"`
	keeperError                                          corootClickHouseKeeperError
	quietKeeperRead                                      bool
}

type corootClickHouseKeeperError struct {
	LastErrorUnix, ReadAtUnix uint64
}

func (r corootClickHouseReplica) hasKeeperQueueError() bool {
	return r.QueueErrorAbsent == 0 && r.QueueErrorCode == clickHouseKeeperExceptionCode
}

func (r corootClickHouseReplica) queueHoldReason() string {
	if r.QueueErrorAbsent == 1 && r.QueueErrorCode == 0 {
		return ""
	}
	// ClickHouse 26.10.3.7 can retain a queue exception after Keeper recovers.
	// Require later queue progress or independently confirmed current Keeper
	// reads, and prove that the log and execution queue are caught up.
	switch {
	case !r.hasKeeperQueueError():
		return "queue exception type is unqualified"
	case r.keeperError.LastErrorUnix == 0:
		return "local Keeper error time unavailable"
	case r.needsQuietKeeperRead() && !r.quietKeeperRead:
		return "no observed queue update after the Keeper error"
	case r.LastQueueUpdateUnix > r.keeperError.ReadAtUnix:
		return "queue update follows the error-ledger read"
	case r.LogMaximum == 0 || r.LogPointer == 0:
		return "replication log progress unavailable"
	case r.LogPointer-1 != r.LogMaximum:
		return "replication log and queue pointer disagree"
	case r.QueueDepth != "0":
		return "replication work remains queued"
	case r.FutureParts != "0":
		return "future parts remain"
	case r.LostParts != "0":
		return "zero lost parts are unverified"
	case r.DelaySeconds != "0":
		return "zero replica lag is unverified"
	default:
		return ""
	}
}

func (r corootClickHouseReplica) needsQuietKeeperRead() bool {
	return r.hasKeeperQueueError() && r.keeperError.LastErrorUnix >= r.LastQueueUpdateUnix
}

func proveQuietClickHouseKeeperRead(before, after corootClickHouseReplica, members [2]string, servingOnly string) bool {
	// On the pinned server, last_queue_update changes only when entries are
	// copied into the queue. These independent system.replicas reads both
	// fetched the same log cursor and active identities from Keeper.
	expected := slices.Clone(members[:])
	slices.Sort(expected)
	if servingOnly != "" && slices.Equal(before.ActiveReplicaNames, []string{servingOnly}) && slices.Contains(expected, servingOnly) {
		expected = []string{servingOnly}
	}
	idle := func(row corootClickHouseReplica) bool {
		return row.needsQuietKeeperRead() && row.KeeperErrorAbsent == 1 &&
			row.ActiveReplicas == len(expected) && row.TotalReplicas == 2 && slices.Equal(row.ActiveReplicaNames, expected) &&
			row.ReadOnly == "0" && row.SessionExpired == "0" && row.PartsToCheck == "0" &&
			row.QueueDepth == "0" && row.FutureParts == "0" && row.LostParts == "0" && row.DelaySeconds == "0" &&
			row.LogMaximum > 0 && row.LogPointer > 0 && row.LogPointer-1 == row.LogMaximum &&
			row.keeperError.LastErrorUnix > 0 && row.keeperError.LastErrorUnix < row.KeeperReadAtUnix &&
			row.KeeperReadAtUnix <= row.keeperError.ReadAtUnix
	}
	return members[0] != "" && members[1] != "" && members[0] != members[1] && idle(before) && idle(after) &&
		before.Database == after.Database && before.Name == after.Name && before.Engine == after.Engine &&
		before.Replica == after.Replica && before.KeeperPath == after.KeeperPath &&
		before.LogMaximum == after.LogMaximum && before.LogPointer == after.LogPointer &&
		before.LastQueueUpdateUnix == after.LastQueueUpdateUnix &&
		before.keeperError.LastErrorUnix == after.keeperError.LastErrorUnix &&
		after.KeeperReadAtUnix >= before.keeperError.ReadAtUnix
}

type corootClickHouseStorageSummary struct {
	Tables, Replicated, Local, Views int
	MaxReplicaDelaySeconds           uint64
	CopyConfirmation                 [2]string
}

func readClickHouseStorageRows[T any](raw []byte) ([]T, error) {
	if len(raw) > corootClickHouseMaxBytes {
		return nil, errCorootClickHouseStorage
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("query returned no rows: %w", errCorootClickHouseStorage)
	}
	lines := bytes.Split(trimmed, []byte("\n"))
	if len(lines) > corootClickHouseMaxRows {
		return nil, errCorootClickHouseStorage
	}
	rows := make([]T, 0, len(lines))
	for _, line := range lines {
		line = bytes.TrimSpace(line)
		if len(line) == 0 || line[0] != '{' {
			return nil, errCorootClickHouseStorage
		}
		decoder := json.NewDecoder(bytes.NewReader(line))
		decoder.DisallowUnknownFields()
		var row T
		var trailing any
		if decoder.Decode(&row) != nil || decoder.Decode(&trailing) != io.EOF {
			return nil, errCorootClickHouseStorage
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func classifyCorootClickHouseStorage(members [2]string, tables [2][]corootClickHouseTable,
	replicas [2][]corootClickHouseReplica) (corootClickHouseStorageSummary, error) {
	var none, counts corootClickHouseStorageSummary
	if members[0] == "" || members[1] == "" || members[0] == members[1] {
		return none, errCorootClickHouseStorage
	}
	type tableName struct{ database, name string }
	var catalogs [2]map[tableName]string
	for member, rows := range tables {
		catalogs[member] = make(map[tableName]string, len(rows))
		for _, row := range rows {
			key := tableName{row.Database, row.Name}
			if row.Database == "" || row.Name == "" || row.Engine == "" || catalogs[member][key] != "" {
				return none, errCorootClickHouseStorage
			}
			catalogs[member][key] = row.Engine
		}
	}
	if len(catalogs[0]) == 0 || !maps.Equal(catalogs[0], catalogs[1]) {
		return none, fmt.Errorf("table catalogs differ or are empty: %w", errCorootClickHouseStorage)
	}
	replicated := make(map[tableName]string)
	counts.Tables = len(catalogs[0])
	for key, engine := range catalogs[0] {
		switch {
		case strings.HasPrefix(engine, "Replicated") && strings.HasSuffix(engine, "MergeTree"):
			replicated[key] = engine
			counts.Replicated++
		case engine == "View":
			counts.Views++
		default:
			counts.Local++
		}
	}
	if counts.Replicated == 0 {
		return none, fmt.Errorf("neither table catalog identifies replicated storage: %w", errCorootClickHouseStorage)
	}
	var paths [2]map[tableName]string
	for member, rows := range replicas {
		paths[member] = make(map[tableName]string, len(rows))
		for _, row := range rows {
			key := tableName{row.Database, row.Name}
			delay, err := strconv.ParseUint(row.DelaySeconds, 10, 64)
			if want, ok := replicated[key]; !ok || want != row.Engine || row.Replica != members[member] ||
				!strings.HasPrefix(row.KeeperPath, "/") || paths[member][key] != "" {
				return none, fmt.Errorf("replica identity did not match the table catalog for member %d: %w", member, errCorootClickHouseStorage)
			}
			var signals []string
			queueSignal := "replication queue exception"
			if row.QueueErrorCode != 0 {
				queueSignal = fmt.Sprintf("%s (ClickHouse code %d)", queueSignal, row.QueueErrorCode)
			}
			queueHold := row.queueHoldReason()
			for _, check := range []struct {
				signal string
				ok     bool
			}{
				{"active replicas", row.ActiveReplicas == 2},
				{"total replicas", row.TotalReplicas == 2},
				{"read-only replica", row.ReadOnly == "0"},
				{"Keeper session", row.SessionExpired == "0"},
				{"parts pending verification", row.PartsToCheck == "0"},
				{"replica delay observation", err == nil},
				{queueSignal + ": " + queueHold, queueHold == ""},
				{"Keeper exception", row.KeeperErrorAbsent == 1},
			} {
				if !check.ok {
					signals = append(signals, check.signal)
				}
			}
			if len(signals) != 0 {
				return none, fmt.Errorf("replication health was unverified for member %d (%s): %w",
					member, strings.Join(signals, ", "), errCorootClickHouseStorage)
			}
			paths[member][key] = row.KeeperPath
			counts.MaxReplicaDelaySeconds = max(counts.MaxReplicaDelaySeconds, delay)
		}
	}
	if len(paths[0]) != counts.Replicated || !maps.Equal(paths[0], paths[1]) {
		return none, fmt.Errorf("replicated tables do not have matching Keeper paths: %w", errCorootClickHouseStorage)
	}
	return counts, nil
}
