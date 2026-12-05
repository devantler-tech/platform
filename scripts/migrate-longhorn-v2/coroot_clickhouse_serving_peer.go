package main

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
)

func (j corootClickHouseCutoverJournal) verifyServingPeer(ctx context.Context) error {
	_, err := j.readVerifiedServingPeer(ctx, false)
	return err
}

func (j *corootClickHouseCutoverJournal) refreshServingPeer(ctx context.Context) error {
	peer, err := j.readVerifiedServingPeer(ctx, true)
	if err != nil || peer == j.record.servingPeer() {
		return err
	}
	next, err := j.record.withRecoveredPeer(peer)
	if err != nil {
		return err
	}
	return j.write(ctx, next)
}

func (j corootClickHouseCutoverJournal) readVerifiedServingPeer(ctx context.Context, recovering bool) (corootClickHouseSource, error) {
	var none corootClickHouseSource
	r := j.record
	if j.client.context != "admin@prod" || !r.validate() {
		return none, errCorootClickHouseCutover
	}
	cohort := r.Stage.Before
	ordinal := 1 - r.Stage.Ordinal
	read := func() (corootClickHouseSource, error) {
		controller, err := j.client.get(ctx, "statefulset", corootClickHouseNamespace, cohort.Controller.Name, false)
		if err != nil || !recoveredNativeObject(controller, "apps/v1", "StatefulSet", corootClickHouseNamespace) ||
			benchmarkIdentity(controller) != cohort.Controller ||
			value(controller, "metadata", "generation") != cohort.Generation ||
			text(controller, "status", "currentRevision") != cohort.Revision ||
			text(controller, "status", "updateRevision") != cohort.Revision {
			return corootClickHouseSource{}, errors.Join(err, errCorootClickHouseCutover)
		}
		attachments, err := j.client.list(ctx, "volumeattachments.storage.k8s.io", "")
		if err != nil {
			return corootClickHouseSource{}, err
		}
		return readCorootClickHouseSource(ctx, j.client, cohort.Controller, cohort.Revision, ordinal, attachments)
	}
	before, err := read()
	if err != nil {
		return none, err
	}
	if before != r.servingPeer() {
		if !recovering {
			return none, errCorootClickHouseCutover
		}
		if _, err := r.withRecoveredPeer(before); err != nil {
			return none, err
		}
	}
	rawTables, err := j.client.readCorootClickHouseCatalog(ctx, before, corootClickHouseTablesQuery)
	if err != nil {
		return none, err
	}
	tables, err := readClickHouseStorageRows[corootClickHouseTable](rawTables)
	if err != nil {
		return none, err
	}
	members := [2]string{cohort.Members[0].Pod.Name, cohort.Members[1].Pod.Name}
	servingOnly, err := j.allowedSingleClickHousePeer(ctx)
	if err != nil {
		return none, err
	}
	replicas, err := j.client.readCorootClickHouseReplicas(ctx, before, members, servingOnly)
	if err != nil || !corootClickHousePeerReplicasWritable(before.Pod.Name, tables, replicas) {
		return none, errors.Join(err, errCorootClickHouseCutover)
	}
	if servingOnly != "" {
		confirmed, err := j.allowedSingleClickHousePeer(ctx)
		if err != nil || confirmed != servingOnly {
			return none, errors.Join(err, errCorootClickHouseCutover)
		}
	}
	after, err := read()
	if err != nil || after != before {
		return none, errors.Join(err, errCorootClickHouseCutover)
	}
	return after, nil
}

// A single active Keeper identity is expected only after this journal's
// eviction has reached the original Pod or its clean exit has been recorded.
func (j corootClickHouseCutoverJournal) allowedSingleClickHousePeer(ctx context.Context) (string, error) {
	r := j.record
	phase := slices.Index(corootClickHouseCutoverPhases, r.Phase)
	eviction := slices.Index(corootClickHouseCutoverPhases, "eviction-requested")
	if phase < eviction || phase >= slices.Index(corootClickHouseCutoverPhases, "member-released") {
		return "", nil
	}
	selected := r.Stage.Before.Members[r.Stage.Ordinal]
	pod, err := j.client.get(ctx, "pod", corootClickHouseNamespace, selected.Pod.Name, true)
	if err != nil {
		return "", err
	}
	peer := r.servingPeer().Pod.Name
	if pod == nil && phase > eviction {
		return peer, nil
	}
	if !corootClickHousePodMatchesMember(pod, selected) {
		return "", nil
	}
	requested, err := time.Parse(time.RFC3339Nano, r.StopRequestedAt)
	if err != nil {
		return "", err
	}
	deleted, err := time.Parse(time.RFC3339Nano, text(pod, "metadata", "deletionTimestamp"))
	if err != nil || deleted.Before(requested.Truncate(time.Second)) {
		return "", nil
	}
	finalizers, _ := value(pod, "metadata", "finalizers").([]any)
	if (len(finalizers) == 1 && finalizers[0] == corootClickHouseCopyFinalizer) ||
		(phase > eviction && proveCorootClickHouseCleanShutdown(pod, selected, requested, time.Now()) == nil) {
		return peer, nil
	}
	return "", nil
}

func corootClickHousePeerReplicasWritable(member string, tables []corootClickHouseTable, replicas []corootClickHouseReplica) bool {
	if member == "" || len(replicas) == 0 {
		return false
	}
	type table struct{ database, name string }
	expected := make(map[table]string, len(replicas))
	for _, row := range tables {
		if !strings.HasPrefix(row.Engine, "Replicated") || !strings.HasSuffix(row.Engine, "MergeTree") {
			continue
		}
		name := table{row.Database, row.Name}
		if name.database == "" || name.name == "" || expected[name] != "" {
			return false
		}
		expected[name] = row.Engine
	}
	for _, row := range replicas {
		name := table{row.Database, row.Name}
		_, delayErr := strconv.ParseUint(row.DelaySeconds, 10, 64)
		engine, exists := expected[name]
		if !exists || engine != row.Engine ||
			row.Replica != member || !strings.HasPrefix(row.KeeperPath, "/") ||
			row.ActiveReplicas < 1 || row.ActiveReplicas > 2 || row.TotalReplicas != 2 ||
			row.ReadOnly != "0" || row.SessionExpired != "0" || row.PartsToCheck != "0" || row.LostParts != "0" ||
			row.KeeperErrorAbsent != 1 || row.queueHoldReason() != "" || delayErr != nil {
			return false
		}
		delete(expected, name)
	}
	return len(expected) == 0
}
