package main

import (
	"context"
	"errors"
	"time"
)

const fleetDMArchivedJournalUID = "storage.platform.devantler.tech/fleetdm-archived-journal-uid"

func fleetDMRearmEligibleRecovery(prior fleetDMCutoverRecord) bool {
	if !prior.valid() || prior.Recovery != fleetDMOriginalRecoveryComplete {
		return false
	}
	switch prior.Phase {
	case "stop-requested", "copy-release-requested":
		// An interrupted release may have reached the destination. The
		// rearmed attempt must prove it empty and detached before pausing.
		return true
	case "copy-requested":
		return prior.Copy.Pod == (benchmarkResource{})
	default:
		return false
	}
}

func fleetDMRearmEvidenceMatches(prior fleetDMCutoverRecord, witness fleetDMMySQLCutoverSource) bool {
	if !fleetDMRearmEligibleRecovery(prior) ||
		witness.Stage != prior.Witness.Stage || witness.Journal != prior.Witness.Journal ||
		witness.MySQLIdentity != prior.Witness.MySQLIdentity {
		return false
	}
	original, restored := prior.Witness.Original, witness.Original
	volume := restored.Volume
	volume.ClaimVersion, volume.PVVersion = original.Volume.ClaimVersion, original.Volume.PVVersion
	if volume != original.Volume || restored.HelmRelease != original.HelmRelease || restored.Controller != original.Controller ||
		restored.Generation != original.Generation+2 || restored.Revision != original.Revision ||
		restored.Pod == original.Pod || restored.Container == original.Container {
		return false
	}
	started, err := time.Parse(time.RFC3339Nano, restored.StartedAt)
	stopped, _ := time.Parse(time.RFC3339Nano, prior.ShutdownRequested)
	return err == nil && started.After(stopped) &&
		witness.Stage.matchesCutoverVolume(restored.Volume)
}

func (c client) rearmFleetDMCutover(ctx context.Context, cm object, prior fleetDMCutoverRecord, run, source, dispatchSource string) error {
	if c.context != "admin@prod" || !validBenchmarkOwner(run, source) || run == prior.Run ||
		!fleetDMRearmEligibleRecovery(prior) {
		return errFleetDMCutoverJournal
	}
	stage := prior.Witness.Stage
	witness, observation, err := readFleetDMMySQLCutoverScope(ctx, c, run, source, stage.AttemptRun, stage.AttemptSource)
	if err != nil || !fleetDMRearmEvidenceMatches(prior, witness) {
		return errors.Join(err, errFleetDMMySQLCutoverSource)
	}
	witness.RestoredObservation = observation
	if witness.Original.Node != stage.Node {
		witness.QualifiedCopyNode, err = c.qualifyFleetDMCopyNode(ctx, witness, run, source)
		if err != nil {
			return err
		}
	}
	helm, err := c.get(ctx, "helmrelease", fleetDMNamespace, fleetDMNamespace, false)
	if err != nil {
		return err
	}
	if _, err := fleetDMPauseReleaseChanges(helm, witness.Original.HelmRelease, run, source); err != nil {
		return err
	}
	next := fleetDMCutoverRecord{Run: run, Source: source, AttemptRun: run, AttemptSource: source, AttemptDispatchSource: dispatchSource,
		Phase: "qualified", Witness: witness, ExplicitHelmSuspend: value(helm, "spec", "suspend") != nil}
	desired, err := next.object()
	if err != nil {
		return err
	}
	if err := c.verifyFleetDMOriginalProviderSource(ctx, next); err != nil {
		return err
	}
	if err := probeFleetDMApplication(ctx); err != nil {
		return err
	}
	if err := c.verifyFleetDMLogChannel(ctx, witness.Original); err != nil {
		return err
	}
	if err := c.archiveFleetDMRecoveryJournal(ctx, cm, prior, source); err != nil {
		return err
	}
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return err
	}
	const ownerPath = "/metadata/annotations/storage.platform.devantler.tech~1fleetdm-cutover-owner"
	writeErr := c.patch(ctx, "configmap", fleetDMCutoverJournalNamespace, cm,
		object{"op": "test", "path": ownerPath, "value": prior.Run + ":" + prior.Source},
		object{"op": "test", "path": "/data/record", "value": text(cm, "data", "record")},
		object{"op": "replace", "path": ownerPath, "value": run + ":" + source},
		object{"op": "replace", "path": "/data/record", "value": text(desired, "data", "record")})
	current, err := c.get(ctx, "configmap", fleetDMCutoverJournalNamespace, fleetDMCutoverJournalName, false)
	actual, decodeErr := readFleetDMCutoverRecord(current)
	if err != nil || decodeErr != nil || benchmarkIdentity(current) != benchmarkIdentity(cm) || actual != next {
		return errors.Join(err, decodeErr, writeErr, errFleetDMCutoverJournal)
	}
	return nil
}

func (c client) archiveFleetDMRecoveryJournal(ctx context.Context, cm object, prior fleetDMCutoverRecord, source string) error {
	previous, err := prior.object()
	if err != nil || text(previous, "data", "record") != text(cm, "data", "record") {
		return errors.Join(err, errFleetDMCutoverJournal)
	}
	name := "longhorn-v2-fleetdm-mysql-recovered-" + prior.AttemptRun
	uid := text(cm, "metadata", "uid")
	if !isolationUID.MatchString(uid) {
		return errFleetDMCutoverJournal
	}
	previous["immutable"] = true
	valueObject(previous, "metadata")["name"] = name
	valueObject(previous, "metadata", "annotations")[fleetDMArchivedJournalUID] = uid
	archived, err := c.get(ctx, "configmap", fleetDMCutoverJournalNamespace, name, true)
	if err != nil {
		return err
	}
	var createErr error
	if archived == nil {
		_, createErr = c.create(ctx, source, previous)
		archived, err = c.get(ctx, "configmap", fleetDMCutoverJournalNamespace, name, false)
	}
	if err != nil || !recoveredNativeObject(archived, "v1", "ConfigMap", fleetDMCutoverJournalNamespace) ||
		text(archived, "metadata", "name") != name || value(archived, "immutable") != true ||
		text(archived, "metadata", "annotations", fleetDMArchivedJournalUID) != uid ||
		text(archived, "metadata", "annotations", fleetDMPauseOwner) != prior.Run+":"+prior.Source ||
		len(valueObject(archived, "data")) != 1 || text(archived, "data", "record") != text(previous, "data", "record") {
		return errors.Join(err, createErr, errFleetDMCutoverJournal)
	}
	return nil
}
