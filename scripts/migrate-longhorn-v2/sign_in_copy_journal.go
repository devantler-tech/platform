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
	AttemptRun, AttemptSource                          string
	Original, Target, PV, Volume, Policy, Binding      benchmarkResource
	Isolation, Gate, Pod                               benchmarkResource
}

func (j signInCopyJournal) mutationSource() string { return j.record.AttemptSource }

func signInCopyBeforeTarget(r signInCopyRecord) bool {
	if r.Target != (benchmarkResource{}) || r.PV != (benchmarkResource{}) || r.Volume != (benchmarkResource{}) ||
		r.Isolation != (benchmarkResource{}) || r.Gate != (benchmarkResource{}) || r.Pod != (benchmarkResource{}) {
		return false
	}
	name := text(signInCopyFence(r.Run, r.Source, ""), "metadata", "name")
	switch r.Phase {
	case "qualified", "policy-create-requested":
		return r.Policy == (benchmarkResource{}) && r.Binding == (benchmarkResource{})
	case "binding-create-requested":
		return stageResourceMatches(r.Policy, name, "") && r.Binding == (benchmarkResource{})
	case "fence-installed":
		return stageResourceMatches(r.Policy, name, "") && stageResourceMatches(r.Binding, name, "") && r.Policy.UID != r.Binding.UID
	default:
		return false
	}
}

func openSignInCopyJournal(ctx context.Context, c client, requested signInCopyRecord) (signInCopyJournal, error) {
	j, err := readSignInCopyJournal(ctx, c)
	if err != nil {
		return signInCopyJournal{}, err
	}
	requested.AttemptRun, requested.AttemptSource = requested.Run, requested.Source
	if j.object == nil {
		return newSignInCopyJournal(ctx, c, requested)
	}
	if !signInCopyBeforeTarget(j.record) {
		return signInCopyJournal{}, errSignInCopyJournal
	}
	if err := j.adoptAttempt(ctx, requested); err != nil {
		return signInCopyJournal{}, err
	}
	return j, nil
}

func readSignInCopyJournal(ctx context.Context, c client) (signInCopyJournal, error) {
	cm, err := c.get(ctx, "configmap", "longhorn-system", signInCopyJournalName, true)
	if err != nil || cm == nil {
		return signInCopyJournal{}, err
	}
	var old signInCopyRecord
	if decodeIsolationJSON([]byte(text(cm, "data", "record")), &old) != nil ||
		!validBenchmarkOwner(old.Run, old.Source) || !validBenchmarkOwner(old.AttemptRun, old.AttemptSource) {
		return signInCopyJournal{}, errSignInCopyJournal
	}
	j := signInCopyJournal{c: c, object: cm, record: old}
	if _, err := j.current(ctx); err != nil {
		return signInCopyJournal{}, err
	}
	return j, nil
}

func (j *signInCopyJournal) adoptAttempt(ctx context.Context, requested signInCopyRecord) error {
	old := j.record
	if old.AttemptRun == requested.Run || old.Confirmation != requested.Confirmation || old.Original != requested.Original ||
		old.Node != requested.Node || old.Generation != requested.Generation {
		return errSignInCopyJournal
	}
	previous, err := previousMigrationRun(ctx, j.c, old.AttemptRun, old.AttemptSource)
	if err != nil || !failedSignInCopyAttempt(previous) {
		return errors.Join(err, errSignInCopyJournal)
	}
	next := old
	next.AttemptRun, next.AttemptSource = requested.Run, requested.Source
	return j.replaceRecord(ctx, next)
}

func failedSignInCopyAttempt(run object) bool {
	switch text(run, "conclusion") {
	case "failure", "cancelled", "timed_out":
		return true
	default:
		return false
	}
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
	next := j.record
	next.Phase = phase
	if update != nil {
		update(&next)
	}
	return j.replaceRecord(ctx, next)
}

func (j *signInCopyJournal) replaceRecord(ctx context.Context, next signInCopyRecord) error {
	current, err := j.current(ctx)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err := sourceCurrent(ctx, j.c.run, next.AttemptSource); err != nil {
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
