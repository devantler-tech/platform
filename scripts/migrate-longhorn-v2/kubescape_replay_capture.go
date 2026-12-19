package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/devantler-tech/platform/internal/strictjson"
)

const (
	kubescapeManifestResource = "vulnerabilitymanifests.spdx.softwarecomposition.kubescape.io"
	kubescapeManifestAPI      = "spdx.softwarecomposition.kubescape.io/v1beta1"
)

type kubescapeWitnessObservation struct {
	Capture kubescapeWitnessCapture
	Archive kubescapeQualifiedArchive
}

func observeKubescapeReplayWitness(ctx context.Context, c client, source string, names []string) (kubescapeWitnessObservation, error) {
	var zero kubescapeWitnessObservation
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
	if names == nil {
		names, err = c.selectKubescapeScanNames(ctx, started)
		if err != nil {
			return zero, err
		}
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
	capture := kubescapeWitnessCapture{
		Started: started, Completed: completed, Storage: archive.Storage, Backup: archive.Source.Backup, Records: second,
	}
	return kubescapeWitnessObservation{Capture: capture, Archive: archive}, nil
}

func (c client) selectKubescapeScanNames(ctx context.Context, started time.Time) ([]string, error) {
	first, err := c.list(ctx, kubescapeManifestResource, kubescapeReplayNamespace)
	if err != nil {
		return nil, errKubescapeArchiveWitness
	}
	second, err := c.list(ctx, kubescapeManifestResource, kubescapeReplayNamespace)
	if err != nil {
		return nil, errKubescapeArchiveWitness
	}
	names, err := stableKubescapeScanNames(first, second, started)
	if err != nil {
		return nil, err
	}
	var selected []string
	// Most manifest lists omit the full scan source. Confirm that the
	// stable candidates also have a full payload under a named read.
	for _, name := range names[:min(16, len(names))] {
		if _, err := c.readKubescapeScanRecord(ctx, name, started); err == nil {
			selected = append(selected, name)
		}
		if len(selected) == 8 {
			break
		}
	}
	if len(selected) < 3 {
		return nil, errKubescapeArchiveWitness
	}
	return selected, nil
}

func stableKubescapeScanNames(first, second []object, started time.Time) ([]string, error) {
	if !recoveredStorageInventory(first, kubescapeManifestAPI, "VulnerabilityManifest", kubescapeReplayNamespace) ||
		!recoveredStorageInventory(second, kubescapeManifestAPI, "VulnerabilityManifest", kubescapeReplayNamespace) {
		return nil, errKubescapeArchiveWitness
	}
	type metadata struct {
		ID      benchmarkResource
		Created time.Time
		Version string
	}
	native := func(item object) metadata {
		created, _ := time.Parse(time.RFC3339Nano, text(item, "metadata", "creationTimestamp"))
		if value(item, "metadata", "deletionTimestamp") != nil || created.IsZero() || !created.Before(started) {
			return metadata{}
		}
		return metadata{benchmarkIdentity(item), created.UTC(), text(item, "metadata", "resourceVersion")}
	}
	previous := make(map[string]metadata, len(first))
	for _, item := range first {
		entry := native(item)
		if entry != (metadata{}) {
			previous[entry.ID.Name] = entry
		}
	}
	var stable []metadata
	for _, item := range second {
		entry := native(item)
		if entry != (metadata{}) && entry == previous[entry.ID.Name] {
			stable = append(stable, entry)
		}
	}
	slices.SortFunc(stable, func(a, b metadata) int {
		if order := a.Created.Compare(b.Created); order != 0 {
			return order
		}
		return cmp.Compare(a.ID.Name, b.ID.Name)
	})
	names := make([]string, len(stable))
	for i, entry := range stable {
		names[i] = entry.ID.Name
	}
	return names, nil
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
		record, err := c.readKubescapeScanRecord(ctx, name, started)
		if err != nil || uids[record.Expected.UID] {
			return nil, errKubescapeArchiveWitness
		}
		records[name] = record
		uids[record.Expected.UID] = true
	}
	return records, nil
}

func (c client) readKubescapeScanRecord(ctx context.Context, name string, started time.Time) (kubescapeScanRecord, error) {
	if len(name) > 253 || !kubeName.MatchString(name) {
		return kubescapeScanRecord{}, errKubescapeArchiveWitness
	}
	raw, err := c.kubectl(ctx, nil, "get", kubescapeManifestResource, name, "--output=json", "--namespace="+kubescapeReplayNamespace)
	if err != nil {
		return kubescapeScanRecord{}, errKubescapeArchiveWitness
	}
	return qualifyKubescapeScanRecord(raw, name, started)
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
	if program == "gh" && len(args) == 2 && args[0] == "api" {
		run, exact := strings.CutPrefix(args[1], "repos/devantler-tech/platform/actions/runs/")
		return exact && validCanonicalRunID(run)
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
		return named(kubescapeReplayNamespace) || slices.Equal(tail, []string{"--output=json", "--namespace=" + kubescapeReplayNamespace})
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
	case "configmap":
		run, exact := strings.CutPrefix(tail[0], kubescapeWitnessReceiptPrefix)
		return exact && validCanonicalRunID(run) && named(kubescapeReplayJournalNamespace)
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
