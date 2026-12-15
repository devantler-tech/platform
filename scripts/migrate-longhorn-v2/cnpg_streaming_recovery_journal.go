package main

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
)

const cnpgStreamingRecoveryOwner = "storage.platform.devantler.tech/stream-recovery-owner"
const cnpgStreamingRecoveryJournalNamespace = "longhorn-system"

var errCNPGStreamingRecoveryJournal = errors.New("the exact streaming recovery checkpoint could not be established")

type cnpgStreamingRecoveryRecord struct {
	Version            int
	Run, Source, Node  string
	DispatchSource     string `json:",omitempty"`
	Database, Phase    string
	Cluster, Standby   benchmarkResource
	SourcePV, SourceLH benchmarkResource
	Barrier            postgresState
	PendingResource    string
	Resources          map[string]benchmarkResource
}

func (r cnpgStreamingRecoveryRecord) workflowSource() string {
	if r.DispatchSource != "" {
		return r.DispatchSource
	}
	return r.Source
}

func (r cnpgStreamingRecoveryRecord) validSourceBinding() bool {
	return validBenchmarkOwner(r.Run, r.Source) && (r.DispatchSource == "" ||
		r.DispatchSource != r.Source && benchmarkSourcePattern.MatchString(r.DispatchSource))
}

type cnpgStreamingRecoveryJournal struct {
	c        client
	identity benchmarkResource
	record   cnpgStreamingRecoveryRecord
}

func newCNPGStreamingRecoveryJournal(ctx context.Context, c client, record cnpgStreamingRecoveryRecord) (cnpgStreamingRecoveryJournal, error) {
	var none cnpgStreamingRecoveryJournal
	if c.context != "admin@prod" || record.Version != 1 || !record.validSourceBinding() ||
		!knownCNPGStreamingRecoveryDatabase(record.Database) || record.Phase != "qualified" ||
		record.PendingResource != "" || len(record.Resources) != 0 || !kubeName.MatchString(record.Node) ||
		record.Cluster.Name != record.Database || !isolationUID.MatchString(record.Cluster.UID) ||
		!isolationUID.MatchString(record.Standby.UID) || !isolationUID.MatchString(record.SourcePV.UID) ||
		!isolationUID.MatchString(record.SourceLH.UID) || !record.Barrier.InRecovery || validPostgresState(record.Barrier) != nil {
		return none, errCNPGStreamingRecoveryJournal
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return none, err
	}
	created, err := c.create(ctx, record.Source, object{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": object{"name": "lh-cnpg-stream-" + record.Database, "namespace": cnpgStreamingRecoveryJournalNamespace,
			"annotations": object{cnpgStreamingRecoveryOwner: record.Run + ":" + record.Source}},
		"data": object{"record": string(raw)},
	})
	if err != nil {
		return none, err
	}
	journal := cnpgStreamingRecoveryJournal{c: c, identity: benchmarkIdentity(created), record: record}
	if _, err := journal.current(ctx); err != nil {
		return none, err
	}
	return journal, nil
}

func (j cnpgStreamingRecoveryJournal) current(ctx context.Context) (object, error) {
	raw, err := json.Marshal(j.record)
	if err != nil {
		return nil, err
	}
	current, err := j.c.get(ctx, "configmap", cnpgStreamingRecoveryJournalNamespace, "lh-cnpg-stream-"+j.record.Database, false)
	if err != nil || !recoveredNativeObject(current, "v1", "ConfigMap", cnpgStreamingRecoveryJournalNamespace) ||
		benchmarkIdentity(current) != j.identity || len(valueObject(current, "data")) != 1 ||
		text(current, "data", "record") != string(raw) ||
		text(current, "metadata", "annotations", cnpgStreamingRecoveryOwner) != j.record.Run+":"+j.record.Source {
		return nil, errors.Join(err, errCNPGStreamingRecoveryJournal)
	}
	return current, nil
}

func (j *cnpgStreamingRecoveryJournal) replace(ctx context.Context, next cnpgStreamingRecoveryRecord) error {
	if next.Run != j.record.Run || next.Source != j.record.Source || next.DispatchSource != j.record.DispatchSource {
		return errCNPGStreamingRecoveryJournal
	}
	current, err := j.current(ctx)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err := sourceCurrent(ctx, j.c.run, j.record.Source); err != nil {
		return err
	}
	writeErr := j.c.patch(ctx, "configmap", cnpgStreamingRecoveryJournalNamespace, current,
		object{"op": "test", "path": "/data/record", "value": text(current, "data", "record")},
		object{"op": "replace", "path": "/data/record", "value": string(raw)})
	observed := cnpgStreamingRecoveryJournal{c: j.c, identity: j.identity, record: next}
	if _, err := observed.current(ctx); err != nil {
		return errors.Join(writeErr, err)
	}
	j.record = next
	return nil
}

// Record the intended object before creating it. A timeout cannot erase an
// uncertain create or give the next run permission to adopt a different UID.
func (j *cnpgStreamingRecoveryJournal) create(ctx context.Context, key string, desired object) (object, error) {
	if j.record.PendingResource != "" || key == "" || j.record.Resources[key] != (benchmarkResource{}) {
		return nil, errCNPGStreamingRecoveryJournal
	}
	next := j.record
	next.PendingResource = key
	if err := j.replace(ctx, next); err != nil {
		return nil, err
	}
	created, err := j.c.create(ctx, j.record.Source, desired)
	if err != nil || !recoveredNativeObject(created, text(desired, "apiVersion"), text(desired, "kind"), text(desired, "metadata", "namespace")) ||
		text(created, "metadata", "name") != text(desired, "metadata", "name") ||
		text(created, "metadata", "annotations", cnpgStreamingRecoveryOwner) != j.record.Run+":"+j.record.Source {
		return nil, errors.Join(err, errCNPGStreamingRecoveryJournal)
	}
	confirmed := j.record
	confirmed.PendingResource = ""
	confirmed.Resources = maps.Clone(j.record.Resources)
	if confirmed.Resources == nil {
		confirmed.Resources = make(map[string]benchmarkResource)
	}
	confirmed.Resources[key] = benchmarkIdentity(created)
	if err := j.replace(ctx, confirmed); err != nil {
		return nil, err
	}
	return created, nil
}
