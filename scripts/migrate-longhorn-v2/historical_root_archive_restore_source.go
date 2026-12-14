package main

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"
)

var errHistoricalRootRestore = errors.New("retained Longhorn snapshot offsite restore is unverified")

var historicalRootOffsiteLine = regexp.MustCompile(
	`^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?Z) HISTORICAL_ROOT_ARCHIVE=OFFSITE engine=v2 uploader=KOPIA run=([1-9][0-9]{0,18} binding_sha256=[a-f0-9]{64})$`,
)

type historicalRootOffsiteArchive struct {
	historicalRootPublishedArchive
	Backup            rustFSBackupReceipt
	BackupPod, Record benchmarkResource
	BackupRun         string
}

func readHistoricalRootOffsiteArchive(ctx context.Context, c client, current, run, source string) (historicalRootOffsiteArchive, error) {
	var zero historicalRootOffsiteArchive
	if c.context != "admin@prod" || !validBenchmarkOwner(run, source) || !validBenchmarkOwner(run, current) {
		return zero, errHistoricalRootRestore
	}
	producer, err := readFinishedWorkflowRun(ctx, c, run, source, false,
		func(path string) bool { return path == historicalRootArchiveWorkflow })
	if err != nil || producer.Attempt != 1 || producer.Conclusion != "success" ||
		verifyHistoricalRootReviewedRevision(ctx, c, current, source,
			historicalRootArchiveWorkflow, "scripts/migrate-longhorn-v2/historical_root_archive_backup.go") != nil {
		return zero, errHistoricalRootRestore
	}
	stage, err := c.get(ctx, "configmap", historicalRootArchiveSystem, historicalRootArchiveIntentName, false)
	if err != nil {
		return zero, errHistoricalRootRestore
	}
	stageRun, stageSource, ok := strings.Cut(text(stage, "metadata", "annotations", releasedV1ArchiveOwner), ":")
	a, err := newReleasedV1ArchiveAssets(stageRun, stageSource, historicalRootArchiveWorker, historicalRootArchiveCapacity)
	if !ok || err != nil {
		return zero, errHistoricalRootRestore
	}
	name := "historical-root-offsite-" + run
	record, err := c.get(ctx, "configmap", a.scope(), name, false)
	if err != nil || !recoveredNativeObject(record, "v1", "ConfigMap", a.scope()) ||
		text(record, "metadata", "name") != name || text(record, "metadata", "annotations", releasedV1ArchiveOwner) != a.owner() ||
		value(record, "immutable") != true || value(record, "binaryData") != nil ||
		text(record, "data", "workflow-run") != run || text(record, "data", "source") != source {
		return zero, errHistoricalRootRestore
	}
	publication, err := readHistoricalRootPublishedArchive(ctx, c, current,
		text(record, "data", "publication-run"), text(record, "data", "publication-source"))
	if err != nil || publication.Destination.Assets != a || publication.Publication.UID != text(record, "data", "publication-receipt-uid") ||
		publication.Proof.Binding != text(record, "data", "binding") || publication.Proof.Digest != text(record, "data", "digest") {
		return zero, errHistoricalRootRestore
	}
	if err := proveHistoricalRootArchiveJob(ctx, c, producer, run, publication.Proof.Binding, historicalRootOffsiteLine); err != nil {
		return zero, err
	}
	backup, pod, err := bindHistoricalRootOffsiteRecord(record, a, run)
	if err != nil {
		return zero, err
	}
	archive := historicalRootOffsiteArchive{historicalRootPublishedArchive: publication,
		Backup: backup, BackupPod: pod, Record: benchmarkIdentity(record), BackupRun: run}
	if err := archive.rebind(ctx, c); err != nil {
		return zero, err
	}
	return archive, nil
}

func bindHistoricalRootOffsiteRecord(record object, a releasedV1ArchiveAssets, run string) (rustFSBackupReceipt, benchmarkResource, error) {
	zero := rustFSBackupReceipt{}
	pod := benchmarkResource{
		Name: text(record, "data", "reader-name"), Namespace: a.scope(), UID: text(record, "data", "reader-uid"),
	}
	raw := text(record, "data", "backup")
	if !validCanonicalRunID(run) || !stageResourceMatches(pod, historicalRootBackupReader+"-"+run, a.scope()) ||
		!isolationUID.MatchString(text(record, "data", "intent-uid")) || len(raw) > 4096 {
		return zero, benchmarkResource{}, errHistoricalRootRestore
	}
	var receipt rustFSBackupReceipt
	if json.Unmarshal([]byte(raw), &receipt) != nil || !receipt.validWithin(historicalRootArchiveBytes) ||
		receipt.Parent.Name != "longhorn-historical-root-"+run {
		return zero, benchmarkResource{}, errHistoricalRootRestore
	}
	canonical, err := json.Marshal(receipt)
	if err != nil || string(canonical) != raw {
		return zero, benchmarkResource{}, errHistoricalRootRestore
	}
	return receipt, pod, nil
}

func (s historicalRootOffsiteArchive) rebind(ctx context.Context, c client) error {
	a := s.Destination.Assets
	record, err := c.get(ctx, "configmap", s.Record.Namespace, s.Record.Name, false)
	if err != nil || benchmarkIdentity(record) != s.Record || value(record, "immutable") != true {
		return errHistoricalRootRestore
	}
	intent, err := c.get(ctx, "configmap", a.scope(), "historical-root-offsite-intent", false)
	if err != nil || !recoveredNativeObject(intent, "v1", "ConfigMap", a.scope()) ||
		text(intent, "metadata", "uid") != text(record, "data", "intent-uid") || value(intent, "immutable") != true ||
		text(intent, "data", "binding") != s.Proof.Binding || text(intent, "data", "workflow-run") != s.BackupRun ||
		text(intent, "data", "backup-name") != s.Backup.Parent.Name || text(intent, "data", "reader-name") != s.BackupPod.Name {
		return errHistoricalRootRestore
	}
	location, locationSpec, err := c.readRustFSBackupLocation(ctx, time.Now())
	if err != nil || location != s.Backup.Location || locationSpec != s.Backup.LocationSpec {
		return errHistoricalRootRestore
	}
	_, desired := historicalRootBackupAssets(a, s.BackupRun)
	got, err := qualifyHistoricalRootBackup(ctx, c, desired, s.Backup.Parent, s.Destination.Claim, s.BackupPod, location, locationSpec)
	if err != nil || got != s.Backup {
		return errors.Join(err, errHistoricalRootRestore)
	}
	return nil
}
