package main

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"slices"
	"time"

	"github.com/devantler-tech/platform/internal/strictjson"
)

const (
	kubescapeManifestResource = "vulnerabilitymanifests.spdx.softwarecomposition.kubescape.io"
	kubescapeManifestAPI      = "spdx.softwarecomposition.kubescape.io/v1beta1"
)

func observeKubescapeReplayWitness(ctx context.Context, c client, source string, names []string) (kubescapeWitnessCapture, error) {
	var zero kubescapeWitnessCapture
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	if !benchmarkSourcePattern.MatchString(source) || sourceCurrent(ctx, c.run, source) != nil {
		return zero, errKubescapeArchiveWitness
	}
	started := time.Now().UTC()
	archive, err := c.readKubescapeQualifiedArchive(ctx, started)
	if err != nil {
		return zero, err
	}
	first, err := c.readKubescapeScanRecords(ctx, names, started)
	if err != nil {
		return zero, err
	}
	second, err := c.readKubescapeScanRecords(ctx, names, started)
	if err != nil || !maps.Equal(first, second) {
		return zero, errKubescapeArchiveWitness
	}
	latest, err := c.readKubescapeQualifiedArchive(ctx, time.Now().UTC())
	if err != nil || latest != archive || sourceCurrent(ctx, c.run, source) != nil {
		return zero, errKubescapeArchiveWitness
	}
	completed := time.Now().UTC()
	if !archive.Completes.Before(started) || !completed.Before(archive.Expires) {
		return zero, errKubescapeArchiveWitness
	}
	return kubescapeWitnessCapture{
		Started: started, Completed: completed, Storage: archive.Storage, Backup: archive.Source.Backup, Records: second,
	}, nil
}

func (c client) readKubescapeScanRecords(ctx context.Context, names []string, started time.Time) (map[string]kubescapeScanRecord, error) {
	if len(names) < 3 || len(names) > 8 || started.IsZero() {
		return nil, errKubescapeArchiveWitness
	}
	records := make(map[string]kubescapeScanRecord, len(names))
	uids := make(map[string]bool, len(names))
	for _, name := range names {
		if len(name) > 253 || !kubeName.MatchString(name) || records[name] != (kubescapeScanRecord{}) {
			return nil, errKubescapeArchiveWitness
		}
		// In the storage API, a list may omit the stored payload. Read each
		// pinned name and retain exact JSON number precision for the hash.
		raw, err := c.kubectl(ctx, nil, "get", kubescapeManifestResource, name, "--output=json", "--namespace="+kubescapeReplayNamespace)
		if err != nil {
			return nil, errKubescapeArchiveWitness
		}
		record, err := qualifyKubescapeScanRecord(raw, name, started)
		if err != nil || uids[record.Expected.UID] {
			return nil, errKubescapeArchiveWitness
		}
		records[name] = record
		uids[record.Expected.UID] = true
	}
	return records, nil
}

func qualifyKubescapeScanRecord(raw []byte, name string, started time.Time) (kubescapeScanRecord, error) {
	var zero kubescapeScanRecord
	if err := strictjson.Validate(raw, nil); err != nil {
		return zero, errKubescapeArchiveWitness
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var manifest object
	if err := d.Decode(&manifest); err != nil || !recoveredNativeObject(manifest, kubescapeManifestAPI, "VulnerabilityManifest", kubescapeReplayNamespace) ||
		text(manifest, "metadata", "name") != name {
		return zero, errKubescapeArchiveWitness
	}
	created, err := time.Parse(time.RFC3339Nano, text(manifest, "metadata", "creationTimestamp"))
	if err != nil || !created.Before(started) || len(valueObject(manifest, "spec", "payload", "source")) == 0 {
		return zero, errKubescapeArchiveWitness
	}
	digest, err := keeperTemplateSHA(valueObject(manifest, "spec"))
	if err != nil {
		return zero, errKubescapeArchiveWitness
	}
	return kubescapeScanRecord{
		Expected: kubescapeReplaySample{
			Namespace: kubescapeReplayNamespace, Name: name, UID: text(manifest, "metadata", "uid"), SpecHash: digest,
		},
		ResourceVersion: text(manifest, "metadata", "resourceVersion"), Created: created.UTC(),
	}, nil
}

func kubescapeWitnessReadAllowed(kubeContext, program string, args ...string) bool {
	if program == "git" {
		return slices.Equal(args, []string{"ls-remote", "--exit-code", "https://github.com/devantler-tech/platform.git", "refs/heads/main"})
	}
	if program != "kubectl" || len(args) < 5 ||
		!slices.Equal(args[:3], []string{"--context=" + kubeContext, "--request-timeout=20s", "get"}) {
		return false
	}
	tail := args[4:]
	named := func(ns string) bool {
		return len(tail) >= 2 && len(tail[0]) <= 253 && kubeName.MatchString(tail[0]) &&
			slices.Equal(tail[1:], append([]string{"--output=json"}, namespaceArgs(ns)...))
	}
	switch args[3] {
	case kubescapeManifestResource:
		return named(kubescapeReplayNamespace)
	case "persistentvolumeclaims":
		return slices.Equal(tail, []string{kubescapeServingClaim, "--output=json", "--namespace=" + kubescapeReplayNamespace})
	case "persistentvolumes":
		return named("")
	case "volumes.longhorn.io":
		return named("longhorn-system")
	case "pods":
		return slices.Equal(tail, []string{"--output=json", "--namespace=" + kubescapeReplayNamespace})
	case "backupstoragelocations.velero.io":
		return slices.Equal(tail, []string{"default", "--output=json", "--namespace=velero"})
	case "backuprepositories.velero.io", "backups.velero.io", "podvolumebackups.velero.io":
		return slices.Equal(tail, []string{"--output=json", "--namespace=velero"})
	default:
		return false
	}
}

func kubescapeWitnessReadCommand(ctx context.Context, input []byte, program string, args ...string) ([]byte, error) {
	if input != nil || !kubescapeWitnessReadAllowed("admin@prod", program, args...) || !commandContextActive(ctx) {
		return nil, errKubescapeArchiveWitness
	}
	return inventoryExecuteCommand(ctx, program, args...)
}
