package main

import (
	"context"
	"encoding/json"
	"errors"
)

const signInCopyJournalName = "longhorn-v2-codex-sign-in"

var errSignInCopyJournal = errors.New("the Codex sign-in copy journal or its recorded custody is unverified")

type signInCopyRecord struct {
	Run, Source, Confirmation, Generation, Node, Phase string
	Original, Target, PV, Volume, Policy, Binding      benchmarkResource
	Isolation, Gate, Pod                               benchmarkResource
}

type signInCopyJournal struct {
	c      client
	object object
	record signInCopyRecord
}

func newSignInCopyJournal(ctx context.Context, c client, record signInCopyRecord) (signInCopyJournal, error) {
	raw, err := json.Marshal(record)
	if err != nil {
		return signInCopyJournal{}, err
	}
	created, err := c.create(ctx, record.Source, object{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": object{
			"name": signInCopyJournalName, "namespace": "longhorn-system",
			"annotations": object{signInCopyOwner: record.Run + ":" + record.Source},
		},
		"data": object{"record": string(raw)},
	})
	if err != nil {
		return signInCopyJournal{}, err
	}
	journal := signInCopyJournal{c: c, object: created, record: record}
	_, err = journal.current(ctx)
	return journal, err
}

func (j signInCopyJournal) current(ctx context.Context) (object, error) {
	seen, err := j.c.get(ctx, "configmap", "longhorn-system", signInCopyJournalName, false)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(j.record)
	if err != nil || !recoveredNativeObject(seen, "v1", "ConfigMap", "longhorn-system") ||
		benchmarkIdentity(seen) != benchmarkIdentity(j.object) || len(valueObject(seen, "data")) != 1 ||
		text(seen, "data", "record") != string(raw) ||
		text(seen, "metadata", "annotations", signInCopyOwner) != j.record.Run+":"+j.record.Source {
		return nil, errSignInCopyJournal
	}
	return seen, nil
}

func (j *signInCopyJournal) advance(ctx context.Context, phase string, update func(*signInCopyRecord)) error {
	current, err := j.current(ctx)
	if err != nil {
		return err
	}
	next := j.record
	next.Phase = phase
	if update != nil {
		update(&next)
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err := sourceCurrent(ctx, j.c.run, j.record.Source); err != nil {
		return err
	}
	writeErr := j.c.patch(ctx, "configmap", "longhorn-system", current,
		object{"op": "test", "path": "/data/record", "value": text(current, "data", "record")},
		object{"op": "replace", "path": "/data/record", "value": string(raw)})
	candidate := signInCopyJournal{c: j.c, object: j.object, record: next}
	if _, err := candidate.current(ctx); err != nil {
		return errors.Join(writeErr, err)
	}
	j.record = next
	return nil
}
