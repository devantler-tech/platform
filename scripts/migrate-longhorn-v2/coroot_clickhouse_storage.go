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
	corootClickHouseMaxRows         = 2048
	corootClickHouseMaxBytes        = 1024 * 1024
	clickHouseKeeperExceptionCode   = 999
	clickHouseReadOnlyExceptionCode = 242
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
	QueueReadOnlyUpdate                                  int
	LastQueueUpdateUnix                                  uint64
	KeeperReadAtUnix                                     uint64
	ActiveReplicaNames                                   []string
	LogMaximum                                           uint64 `json:",string"`
	LogPointer                                           uint64 `json:",string"`
	keeperError                                          corootClickHouseKeeperError
	quietKeeperRead                                      bool
	quietKeeperHold                                      string
	emptyKeeperLog                                       corootClickHouseEmptyLog
}

type corootClickHouseEmptyLog struct {
	Created int64 `json:",string"`
	Changed int64 `json:",string"`
}

func (l corootClickHouseEmptyLog) valid() bool {
	return l.Created > 0 && l.Changed >= l.Created
}

type corootClickHouseKeeperError struct {
	LastErrorUnix, ReadAtUnix uint64
	Count                     uint64 `json:",string"`
}

const (
	clickHouseKeeperProgressUnconfirmed = "the Keeper cursor or queue time lacks verified forward progress"
	clickHouseKeeperLogPending          = "the replica has unread Keeper log entries"
	clickHouseKeeperWorkQueued          = "the replica still has queued work or future parts"
	clickHouseQueueWorkRemaining        = "replication work remains queued"
	clickHouseFuturePartsRemaining      = "future parts remain"
)

func (r corootClickHouseReplica) hasRecoverableQueueError() bool {
	return r.QueueErrorAbsent == 0 &&
		(r.QueueErrorCode == clickHouseKeeperExceptionCode ||
			r.QueueErrorCode == clickHouseReadOnlyExceptionCode && r.QueueReadOnlyUpdate == 1)
}

func (r corootClickHouseReplica) queueHoldReason() string {
	if r.QueueErrorAbsent == 1 && r.QueueErrorCode == 0 {
		return ""
	}
	// ClickHouse 26.10.3.7 retains the last queue exception after a later
	// successful update, including when a previously read-only table recovers.
	// Require later queue progress or independently confirmed current Keeper
	// reads, and prove that the log and execution queue are caught up.
	switch {
	case !r.hasRecoverableQueueError():
		return "queue exception type is unqualified"
	case r.QueueErrorCode == clickHouseReadOnlyExceptionCode && r.keeperError.Count == 0:
		return "local read-only error count unavailable"
	case r.keeperError.LastErrorUnix == 0:
		return "local Keeper error time unavailable"
	case r.needsQuietKeeperRead() && !r.quietKeeperRead:
		if r.quietKeeperHold != "" {
			return "no observed queue update after the Keeper error (" + r.quietKeeperHold + ")"
		}
		return "no observed queue update after the Keeper error"
	case r.LastQueueUpdateUnix > r.keeperError.ReadAtUnix:
		return "queue update follows the error-ledger read"
	case r.LogPointer == 0 && !r.emptyKeeperLog.valid():
		return "replication log progress unavailable"
	case !r.keeperLogConsumed():
		return "replication log and queue pointer disagree"
	case r.QueueDepth != "0":
		return clickHouseQueueWorkRemaining
	case r.FutureParts != "0":
		return clickHouseFuturePartsRemaining
	case r.LostParts != "0":
		return "zero lost parts are unverified"
	case r.DelaySeconds != "0":
		return "zero replica lag is unverified"
	default:
		return ""
	}
}

func (r corootClickHouseReplica) needsQuietKeeperRead() bool {
	return r.hasRecoverableQueueError() &&
		(r.QueueErrorCode == clickHouseReadOnlyExceptionCode || r.keeperError.LastErrorUnix >= r.LastQueueUpdateUnix || r.zeroKeeperCursor())
}

func (r corootClickHouseReplica) hasKeeperWorkToRecheck() bool {
	if r.QueueErrorCode != clickHouseKeeperExceptionCode {
		return false
	}
	// A later successful queue update may still be processing work. Re-read
	// the replica and its error ledger before classifying it as caught up.
	reason := r.queueHoldReason()
	return reason == clickHouseQueueWorkRemaining || reason == clickHouseFuturePartsRemaining
}

func (r corootClickHouseReplica) zeroKeeperCursor() bool {
	return r.LogMaximum == 0 && r.LogPointer == 0
}

func (r corootClickHouseReplica) keeperLogConsumed() bool {
	return (r.LogPointer > 0 && r.LogPointer-1 == r.LogMaximum) ||
		(r.zeroKeeperCursor() && r.emptyKeeperLog.valid())
}

func quietClickHouseKeeperHold(before, after corootClickHouseReplica, members [2]string, servingOnly string) string {
	// On the pinned server, last_queue_update changes when entries are
	// copied into the queue. A settled cursor can advance between samples
	// if the replica processed new entries after the recorded failure.
	expected := slices.Clone(members[:])
	slices.Sort(expected)
	if expected[0] == "" || expected[0] == expected[1] {
		return "the expected replica identities are incomplete"
	}
	if servingOnly != "" && !slices.Contains(expected, servingOnly) {
		return "the serving peer is outside the expected replica pair"
	}
	if servingOnly != "" && slices.Equal(before.ActiveReplicaNames, []string{servingOnly}) {
		expected = []string{servingOnly}
	}
	switch {
	case before.Database != after.Database || before.Name != after.Name || before.Engine != after.Engine ||
		before.Replica != after.Replica || before.KeeperPath != after.KeeperPath:
		return "the table binding changed between samples"
	case before.QueueErrorCode != after.QueueErrorCode:
		return "the queue exception changed between samples"
	case before.keeperError.LastErrorUnix != after.keeperError.LastErrorUnix || before.keeperError.Count != after.keeperError.Count:
		return "the local Keeper error changed between samples"
	case after.KeeperReadAtUnix < before.keeperError.ReadAtUnix:
		return "the second Keeper sample preceded the first error ledger"
	case before.emptyKeeperLog != after.emptyKeeperLog:
		return "the empty Keeper log changed between samples"
	case after.LogMaximum < before.LogMaximum || after.LogPointer < before.LogPointer ||
		after.LastQueueUpdateUnix < before.LastQueueUpdateUnix:
		return "the Keeper cursor or queue time regressed"
	case !keeperSamplesConfirmCurrentProgress(before, after):
		return clickHouseKeeperProgressUnconfirmed
	}
	for _, row := range [2]corootClickHouseReplica{before, after} {
		switch {
		case !row.needsQuietKeeperRead():
			return "the queue exception changed during the quiet proof"
		case row.KeeperErrorAbsent != 1 || row.SessionExpired != "0":
			return "a current Keeper exception or expired session was reported"
		case row.ActiveReplicas != len(expected) || row.TotalReplicas != 2 || !slices.Equal(row.ActiveReplicaNames, expected):
			return "Keeper returned unexpected active replica identities"
		case row.ReadOnly != "0" || row.PartsToCheck != "0":
			return "the replica is read-only or has parts pending verification"
		case row.zeroKeeperCursor() && !row.emptyKeeperLog.valid():
			return "Keeper has not verified an empty zero-pointer log"
		case !row.keeperLogConsumed():
			return clickHouseKeeperLogPending
		case row.QueueDepth != "0" || row.FutureParts != "0":
			return clickHouseKeeperWorkQueued
		case row.LostParts != "0" || row.DelaySeconds != "0":
			return "the replica has lag or lost parts"
		case row.keeperError.LastErrorUnix == 0 || row.keeperError.LastErrorUnix >= row.KeeperReadAtUnix:
			return "the local Keeper error did not precede the sample"
		case row.KeeperReadAtUnix > row.keeperError.ReadAtUnix:
			return "the error ledger preceded the Keeper sample"
		}
	}
	return ""
}

func keeperSamplesConfirmCurrentProgress(before, after corootClickHouseReplica) bool {
	if before.LogMaximum == after.LogMaximum && before.LogPointer == after.LogPointer {
		return before.LastQueueUpdateUnix == after.LastQueueUpdateUnix
	}
	return before.LogPointer > 0 && after.LogMaximum > before.LogMaximum && after.LogPointer > before.LogPointer &&
		after.LastQueueUpdateUnix >= before.LastQueueUpdateUnix && after.LastQueueUpdateUnix > after.keeperError.LastErrorUnix &&
		after.LastQueueUpdateUnix <= after.KeeperReadAtUnix
}

func quietClickHouseHoldSummary(replicas [2][]corootClickHouseReplica) string {
	var reported []string
	for member, rows := range replicas {
		counts := make(map[string]int)
		for _, row := range rows {
			if row.needsQuietKeeperRead() && row.quietKeeperHold != "" {
				counts[row.quietKeeperHold]++
			}
		}
		for _, reason := range slices.Sorted(maps.Keys(counts)) {
			reported = append(reported, fmt.Sprintf("member %d, %d tables (%s)", member, counts[reason], reason))
		}
	}
	return strings.Join(reported, ", ")
}

type corootClickHouseStorageSummary struct {
	Tables, Replicated, Local, Views int
	ProviderVolumes                  int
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
				{"zero lost parts are unverified", row.LostParts == "0"},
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
