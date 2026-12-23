package main

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/devantler-tech/platform/internal/strictjson"
)

const (
	kubescapeWitnessReceiptPrefix = "kubescape-backup-witness-"
	kubescapeWitnessReceiptOwner  = "storage.devantler.tech/kubescape-backup-witness"
)

type kubescapeWitnessReceipt struct {
	Run, Source string
	kubescapeWitnessObservation
	Before *benchmarkResource `json:",omitempty"`
}

type kubescapeWitnessPair struct {
	Before, After     kubescapeWitnessReceipt
	BeforeID, AfterID benchmarkResource
}

func kubescapeWitnessRun(id benchmarkResource) string {
	run, exact := strings.CutPrefix(id.Name, kubescapeWitnessReceiptPrefix)
	if !exact || !validCanonicalRunID(run) || !stageResourceMatches(id, kubescapeWitnessReceiptPrefix+run, kubescapeReplayJournalNamespace) {
		return ""
	}
	return run
}

func (r kubescapeWitnessReceipt) manifest() (object, error) {
	capture, archive := r.Capture, r.Archive
	if !validBenchmarkOwner(r.Run, r.Source) || capture.Storage != archive.Storage ||
		capture.Backup != archive.Source.Backup || !capture.Backup.valid() || capture.Storage.Claim != archive.Source.Claim ||
		capture.Storage.Pod != archive.Source.Pod || !stageResourceMatches(capture.Storage.Claim, kubescapeServingClaim, kubescapeReplayNamespace) ||
		!kubescapeArchivedPodName.MatchString(capture.Storage.Pod.Name) ||
		!stageResourceMatches(capture.Storage.Pod, capture.Storage.Pod.Name, kubescapeReplayNamespace) ||
		!kubeName.MatchString(capture.Storage.PV.Name) || !stageResourceMatches(capture.Storage.PV, capture.Storage.PV.Name, "") ||
		!stageResourceMatches(capture.Storage.Volume, capture.Storage.PV.Name, "longhorn-system") ||
		archive.Starts.IsZero() || !archive.Starts.Before(archive.Completes) || !archive.Completes.Before(capture.Started) ||
		!capture.Started.Before(capture.Completed) || !capture.Completed.Before(archive.Expires) ||
		len(capture.Records) < 3 || len(capture.Records) > 8 {
		return nil, errKubescapeArchiveWitness
	}
	seen := map[string]bool{}
	for name, record := range capture.Records {
		sample := record.Expected
		if !stageResourceMatches(benchmarkResource{Name: sample.Name, Namespace: sample.Namespace, UID: sample.UID}, name, kubescapeReplayNamespace) ||
			!kubeName.MatchString(name) || len(name) > 253 || seen[sample.UID] || !retentionDigest.MatchString(sample.SpecHash) ||
			record.ResourceVersion == "" || record.Created.IsZero() || !record.Created.Before(capture.Started) {
			return nil, errKubescapeArchiveWitness
		}
		seen[sample.UID] = true
	}
	if r.Before != nil {
		if run := kubescapeWitnessRun(*r.Before); run == "" || run == r.Run {
			return nil, errKubescapeArchiveWitness
		}
	}
	payload, err := json.Marshal(r)
	if err != nil || len(payload) > 24<<10 {
		return nil, errKubescapeArchiveWitness
	}
	return object{"apiVersion": "v1", "kind": "ConfigMap", "immutable": true,
		"metadata": object{
			"name": kubescapeWitnessReceiptPrefix + r.Run, "namespace": kubescapeReplayJournalNamespace,
			"labels":      object{kubescapeWitnessReceiptOwner: r.Run, "velero.io/exclude-from-backup": "true"},
			"annotations": object{kubescapeWitnessReceiptOwner: r.Run + ":" + r.Source},
		},
		"data": object{"receipt": string(payload)},
	}, nil
}

func (c client) recordKubescapeWitness(ctx context.Context, r kubescapeWitnessReceipt) error {
	if c.context != "admin@prod" {
		return errKubescapeArchiveWitness
	}
	desired, err := r.manifest()
	if err != nil {
		return err
	}
	created, err := c.create(ctx, r.Source, desired)
	if err != nil {
		return err
	}
	id := benchmarkIdentity(created)
	current, err := c.get(ctx, "configmap", kubescapeReplayJournalNamespace, text(desired, "metadata", "name"), false)
	if err != nil || !kubescapeWitnessConfigMapMatches(current, desired, id) {
		return errKubescapeArchiveWitness
	}
	return nil
}

func kubescapeWitnessConfigMapMatches(current, desired object, id benchmarkResource) bool {
	return openBaoAuditReplayAssetMatches(current, desired, id) &&
		text(current, "metadata", "annotations", kubescapeWitnessReceiptOwner) == text(desired, "metadata", "annotations", kubescapeWitnessReceiptOwner)
}

func (c client) readKubescapeWitnessReceipt(ctx context.Context, run string) (kubescapeWitnessReceipt, benchmarkResource, error) {
	var zero kubescapeWitnessReceipt
	var noID benchmarkResource
	if !validCanonicalRunID(run) {
		return zero, noID, errKubescapeArchiveWitness
	}
	current, err := c.get(ctx, "configmap", kubescapeReplayJournalNamespace, kubescapeWitnessReceiptPrefix+run, false)
	if err != nil {
		return zero, noID, errKubescapeArchiveWitness
	}
	data := []byte(text(current, "data", "receipt"))
	var r kubescapeWitnessReceipt
	if len(data) > 24<<10 || strictjson.Validate(data, nil) != nil || json.Unmarshal(data, &r) != nil || r.Run != run {
		return zero, noID, errKubescapeArchiveWitness
	}
	desired, err := r.manifest()
	id := benchmarkIdentity(current)
	if err != nil || !kubescapeWitnessConfigMapMatches(current, desired, id) {
		return zero, noID, errKubescapeArchiveWitness
	}
	owner, err := readFinishedMigrationRun(ctx, c, r.Run, r.Source)
	if err != nil || owner.Conclusion != "success" || owner.Attempt != 1 {
		return zero, noID, errKubescapeArchiveWitness
	}
	return r, id, nil
}

func (c client) readKubescapeWitnessPair(ctx context.Context, afterRun string) (kubescapeWitnessPair, error) {
	var zero kubescapeWitnessPair
	after, afterID, err := c.readKubescapeWitnessReceipt(ctx, afterRun)
	if err != nil || after.Before == nil {
		return zero, errKubescapeArchiveWitness
	}
	run := kubescapeWitnessRun(*after.Before)
	before, beforeID, err := c.readKubescapeWitnessReceipt(ctx, run)
	if err != nil || before.Before != nil || beforeID != *after.Before || beforeID.UID == afterID.UID {
		return zero, errKubescapeArchiveWitness
	}
	if _, err := bindKubescapeArchiveWitness(after.Archive, before.Capture, after.Capture); err != nil {
		return zero, err
	}
	return kubescapeWitnessPair{Before: before, After: after, BeforeID: beforeID, AfterID: afterID}, nil
}
