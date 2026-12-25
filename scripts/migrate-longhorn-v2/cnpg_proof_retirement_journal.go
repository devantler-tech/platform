package main

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
)

var errCNPGProofRetirementJournal = errors.New("the database proof retirement journal is unverified")

type cnpgProofRetirement struct {
	c        client
	scope    cnpgProofRetirementScope
	journal  benchmarkResource
	progress cnpgProofRetirementProgress
}

func readCNPGProofRetirementJournal(ctx context.Context, c client, scope cnpgProofRetirementScope) (object, cnpgProofRetirementProgress, error) {
	var progress cnpgProofRetirementProgress
	name := "longhorn-v2-db-proof-retire-" + scope.record.Target
	cm, err := c.get(ctx, "configmap", "longhorn-system", name, true)
	if err != nil || cm == nil {
		return nil, progress, err
	}
	if !recoveredNativeObject(cm, "v1", "ConfigMap", "longhorn-system") || text(cm, "metadata", "name") != name ||
		text(cm, "metadata", "labels", "app.kubernetes.io/managed-by") != "github-actions" ||
		decodeIsolationJSON([]byte(text(cm, "data", "record")), &progress) != nil ||
		!validCNPGProofRetirementProgress(scope, progress) {
		return nil, progress, errCNPGProofRetirementJournal
	}
	return cm, progress, nil
}

func openCNPGProofRetirement(ctx context.Context, c client, scope cnpgProofRetirementScope, source, run string) (*cnpgProofRetirement, error) {
	if c.context != "admin@prod" || !validBenchmarkOwner(run, source) {
		return nil, errCNPGProofRetirementJournal
	}
	cm, progress, err := readCNPGProofRetirementJournal(ctx, c, scope)
	if err != nil {
		return nil, err
	}
	r := &cnpgProofRetirement{c: c, scope: scope, journal: benchmarkIdentity(cm), progress: progress}
	if cm == nil {
		err = r.begin(ctx, source, run)
		return r, err
	}
	if progress.Run != run && progress.Phase != cnpgProofRetirementComplete {
		previous, err := readFinishedMigrationRunAttempt(ctx, c, progress.Run, progress.Source, true)
		if err != nil || previous.Path != ".github/workflows/prepare-longhorn-v2-node.yaml" {
			return nil, errCNPGProofRetirementJournal
		}
		next := progress
		next.Run, next.Source = run, source
		if err := r.writeProgress(ctx, cm, next); err != nil {
			return nil, err
		}
	} else if progress.Run == run && progress.Source != source {
		return nil, errCNPGProofRetirementJournal
	}
	return r, nil
}

func (r *cnpgProofRetirement) begin(ctx context.Context, source, run string) error {
	progress := cnpgProofRetirementProgress{Run: run, Source: source, Digest: r.scope.digest, Phase: cnpgProofHibernationRequested}
	body, err := json.Marshal(progress)
	if err != nil || !validCNPGProofRetirementProgress(r.scope, progress) {
		return errCNPGProofRetirementJournal
	}
	if err := r.checkProof(ctx, source); err != nil {
		return err
	}
	name := "longhorn-v2-db-proof-retire-" + r.scope.record.Target
	created, err := r.c.create(ctx, source, object{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": object{"name": name, "namespace": "longhorn-system",
			"labels": object{"app.kubernetes.io/managed-by": "github-actions"}},
		"data": object{"record": string(body)},
	})
	if err != nil {
		return err
	}
	r.journal, r.progress = benchmarkIdentity(created), progress
	_, err = r.guard(ctx)
	return err
}

func (r cnpgProofRetirement) checkProof(ctx context.Context, source string) error {
	cm, _, err := readCNPGProof(ctx, r.c, r.scope.record.Target)
	if err != nil || benchmarkIdentity(cm) != benchmarkIdentity(r.scope.journal) ||
		text(cm, "data", "record") != text(r.scope.journal, "data", "record") {
		return errCNPGProofRetirementJournal
	}
	return sourceCurrent(ctx, r.c.run, source)
}

func (r cnpgProofRetirement) guard(ctx context.Context) (object, error) {
	cm, progress, err := readCNPGProofRetirementJournal(ctx, r.c, r.scope)
	if err != nil || benchmarkIdentity(cm) != r.journal || !reflect.DeepEqual(progress, r.progress) {
		return nil, errCNPGProofRetirementJournal
	}
	return cm, r.checkProof(ctx, progress.Source)
}

func (r *cnpgProofRetirement) advance(ctx context.Context, next cnpgProofRetirementProgress) error {
	if !canAdvanceCNPGProofRetirement(r.scope, r.progress, next) {
		return errCNPGProofRetirementJournal
	}
	cm, err := r.guard(ctx)
	if err != nil {
		return err
	}
	return r.writeProgress(ctx, cm, next)
}

func (r *cnpgProofRetirement) writeProgress(ctx context.Context, cm object, next cnpgProofRetirementProgress) error {
	body, err := json.Marshal(next)
	if err != nil || !validCNPGProofRetirementProgress(r.scope, next) {
		return errCNPGProofRetirementJournal
	}
	if err := r.checkProof(ctx, next.Source); err != nil {
		return err
	}
	if err := r.c.patch(ctx, "configmap", "longhorn-system", cm,
		object{"op": "test", "path": "/data/record", "value": text(cm, "data", "record")},
		object{"op": "replace", "path": "/data/record", "value": string(body)}); err != nil {
		return err
	}
	r.progress = next
	_, err = r.guard(ctx)
	return err
}
