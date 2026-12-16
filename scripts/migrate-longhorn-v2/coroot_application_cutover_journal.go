package main

import (
	"context"
	"encoding/json"
	"errors"
)

type corootApplicationCutoverJournal struct {
	client   client
	identity benchmarkResource
	record   corootApplicationCutoverRecord
}

func beginCorootApplicationCutoverJournal(ctx context.Context, c client, record corootApplicationCutoverRecord) (corootApplicationCutoverJournal, error) {
	var zero corootApplicationCutoverJournal
	if c.context != "admin@prod" || record.Phase != "planned" || record.Run != record.AttemptRun ||
		record.Source != record.AttemptSource || !record.valid() {
		return zero, errCorootApplicationCutover
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return zero, err
	}
	created, err := c.create(ctx, record.Source, object{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": object{
			"name": record.name(), "namespace": "longhorn-system",
			"annotations": object{corootApplicationCopyOwner: record.Run + ":" + record.Source},
		},
		"data": object{"record": string(raw)},
	})
	if err != nil {
		return zero, err
	}
	journal := corootApplicationCutoverJournal{client: c, identity: benchmarkIdentity(created), record: record}
	if _, err := journal.read(ctx, record); err != nil {
		return zero, err
	}
	return journal, nil
}

func (j corootApplicationCutoverJournal) read(ctx context.Context, expected corootApplicationCutoverRecord) (object, error) {
	cm, err := j.client.get(ctx, "configmap", "longhorn-system", j.identity.Name, false)
	if err != nil || benchmarkIdentity(cm) != j.identity {
		return nil, errors.Join(err, errCorootApplicationCutover)
	}
	observed, err := readCorootApplicationCutoverRecord(cm, expected.Stage.Ordinal)
	if err != nil || observed != expected {
		return nil, errors.Join(err, errCorootApplicationCutover)
	}
	return cm, nil
}

func (j *corootApplicationCutoverJournal) advance(ctx context.Context, next corootApplicationCutoverRecord) error {
	if !j.record.canAdvance(next) {
		return errCorootApplicationCutover
	}
	return j.write(ctx, next)
}

func (j *corootApplicationCutoverJournal) advanceRollback(ctx context.Context, next corootApplicationCutoverRecord) error {
	if !j.record.canRollback(next) {
		return errCorootApplicationCutover
	}
	return j.write(ctx, next)
}

func (j *corootApplicationCutoverJournal) write(ctx context.Context, next corootApplicationCutoverRecord) error {
	if j.client.context != "admin@prod" || !next.valid() || next.name() != j.identity.Name {
		return errCorootApplicationCutover
	}
	current, err := j.read(ctx, j.record)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err := sourceCurrent(ctx, j.client.run, next.AttemptSource); err != nil {
		return err
	}
	if err := j.client.patch(ctx, "configmap", "longhorn-system", current,
		object{"op": "test", "path": "/data/record", "value": text(current, "data", "record")},
		object{"op": "replace", "path": "/data/record", "value": string(raw)}); err != nil {
		return err
	}
	if _, err := j.read(ctx, next); err != nil {
		return err
	}
	j.record = next
	return nil
}
