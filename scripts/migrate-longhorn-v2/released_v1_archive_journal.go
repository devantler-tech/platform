package main

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
)

var releasedV1ArchivePhases = [...]string{
	"namespace-requested", "destination-requested", "destination-verified",
	"source-bind-requested", "copy-isolation-requested", "copy-release-requested",
	"copy-isolation-verified", "archive-copied", "original-restored", "complete",
}

type releasedV1ArchiveRecord struct {
	Run, Source, Node, Confirmation, Phase string
	AttemptRun, AttemptSource              string
	SourceVolume                           releasedV1Archive
	Namespace, Destination, PV, Volume     benchmarkResource
	Initializer                            benchmarkResource
	TemporaryClaim, CopyPod, Gate, Policy  benchmarkResource
	CopyIsolation                          recoveryCiliumDatapath
}

func (r releasedV1ArchiveRecord) assets() (releasedV1ArchiveAssets, error) {
	return newReleasedV1ArchiveAssets(r.Run, r.Source, r.Node, r.SourceVolume.Capacity)
}

func (r releasedV1ArchiveRecord) journalName() string {
	input := releasedV1ArchiveInput{PV: r.SourceVolume.PVName, Database: r.SourceVolume.databaseSource()}
	return input.journalName()
}

func (r releasedV1ArchiveRecord) valid() bool {
	a, err := r.assets()
	phase := slices.Index(releasedV1ArchivePhases[:], r.Phase)
	if err != nil || phase < 0 || !validBenchmarkOwner(r.AttemptRun, r.AttemptSource) ||
		!retentionDigest.MatchString(r.Confirmation) || (!r.SourceVolume.weddingSource() && !r.SourceVolume.databaseSource()) {
		return false
	}
	pvName := "pvc-" + r.Destination.UID
	identities := []struct {
		after           int
		id              benchmarkResource
		name, namespace string
	}{
		{1, r.Namespace, a.scope(), ""},
		{2, r.Destination, releasedV1ArchiveDestination, a.scope()},
		{2, r.Initializer, "initialize-archive-destination", a.scope()},
		{2, r.PV, pvName, ""},
		{2, r.Volume, pvName, "longhorn-system"},
		{3, r.TemporaryClaim, releasedV1ArchiveClaim, a.scope()},
		{5, r.CopyPod, "copy-archive", a.scope()},
		{5, r.Gate, releasedV1ArchiveGate, a.scope()},
		{5, r.Policy, a.isolation().Prefix + a.run, a.scope()},
	}
	seen := map[string]bool{
		r.SourceVolume.PVUID: true, r.SourceVolume.VolumeUID: true, r.SourceVolume.TicketUID: true,
		text(r.SourceVolume.OriginalRef, "uid"): true,
	}
	for _, identity := range identities {
		if phase < identity.after {
			if identity.id != (benchmarkResource{}) {
				return false
			}
			continue
		}
		if !stageResourceMatches(identity.id, identity.name, identity.namespace) || seen[identity.id.UID] {
			return false
		}
		seen[identity.id.UID] = true
	}
	if phase < 6 {
		return r.CopyIsolation == (recoveryCiliumDatapath{})
	}
	return r.CopyIsolation.Endpoint.PodUID == r.CopyPod.UID && r.CopyIsolation.PolicyUID == r.Policy.UID &&
		r.CopyIsolation.Endpoint.Node == r.Node && r.CopyIsolation.PolicyGeneration > 0 && r.CopyIsolation.PolicyRevision > 0
}

func (r releasedV1ArchiveRecord) configMap() (object, error) {
	if !r.valid() || r.Phase != releasedV1ArchivePhases[0] {
		return nil, errReleasedV1Archive
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	return object{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": object{"name": r.journalName(), "namespace": "longhorn-system",
			"annotations": object{releasedV1ArchiveOwner: r.Run + ":" + r.Source}},
		"data": object{"record": string(raw)},
	}, nil
}

func readReleasedV1ArchiveRecord(cm object) (releasedV1ArchiveRecord, error) {
	var r releasedV1ArchiveRecord
	if !recoveredNativeObject(cm, "v1", "ConfigMap", "longhorn-system") ||
		decodeIsolationJSON([]byte(text(cm, "data", "record")), &r) != nil || !r.valid() ||
		text(cm, "metadata", "name") != r.journalName() ||
		text(cm, "metadata", "annotations", releasedV1ArchiveOwner) != r.Run+":"+r.Source {
		return releasedV1ArchiveRecord{}, errReleasedV1Archive
	}
	return r, nil
}

func (c client) advanceReleasedV1Archive(ctx context.Context, cm object, next releasedV1ArchiveRecord) error {
	prior, err := readReleasedV1ArchiveRecord(cm)
	if err != nil || !next.valid() || prior.Run != next.Run || prior.Source != next.Source ||
		prior.AttemptRun != next.AttemptRun || prior.AttemptSource != next.AttemptSource ||
		prior.Confirmation != next.Confirmation || prior.Node != next.Node ||
		!reflect.DeepEqual(prior.SourceVolume, next.SourceVolume) ||
		slices.Index(releasedV1ArchivePhases[:], next.Phase) != slices.Index(releasedV1ArchivePhases[:], prior.Phase)+1 {
		return errReleasedV1Archive
	}
	for _, pair := range [][2]benchmarkResource{
		{prior.Namespace, next.Namespace}, {prior.Destination, next.Destination}, {prior.PV, next.PV},
		{prior.Volume, next.Volume}, {prior.TemporaryClaim, next.TemporaryClaim}, {prior.CopyPod, next.CopyPod},
		{prior.Initializer, next.Initializer},
		{prior.Gate, next.Gate}, {prior.Policy, next.Policy},
	} {
		if pair[0] != (benchmarkResource{}) && pair[0] != pair[1] {
			return errReleasedV1Archive
		}
	}
	if prior.CopyIsolation != (recoveryCiliumDatapath{}) && prior.CopyIsolation != next.CopyIsolation {
		return errReleasedV1Archive
	}
	return c.replaceReleasedV1ArchiveRecord(ctx, cm, next)
}

func (c client) replaceReleasedV1ArchiveRecord(ctx context.Context, cm object, next releasedV1ArchiveRecord) error {
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err := sourceCurrent(ctx, c.run, next.AttemptSource); err != nil {
		return err
	}
	return c.patch(ctx, "configmap", "longhorn-system", cm,
		object{"op": "test", "path": "/data/record", "value": text(cm, "data", "record")},
		object{"op": "replace", "path": "/data/record", "value": string(raw)})
}
