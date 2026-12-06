package main

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

const fleetDMCutoverJournalName = "longhorn-v2-fleetdm-mysql-cutover"
const fleetDMCutoverJournalNamespace = "longhorn-system"

var errFleetDMCutoverJournal = errors.New("the exact FleetDM cutover checkpoint could not be established")

type fleetDMCutoverRecord struct {
	Run, Source, AttemptRun, AttemptSource string
	AttemptDispatchSource                  string `json:",omitempty"`
	Phase                                  string
	Witness                                fleetDMMySQLCutoverSource
	ExplicitHelmSuspend                    bool
	ShutdownRequested                      string                  `json:",omitempty"`
	ShutdownVerified                       string                  `json:",omitempty"`
	Copy                                   fleetDMCopyCheckpoint   `json:",omitzero"`
	Rebind                                 fleetDMRebindCheckpoint `json:",omitzero"`
	Recovery                               string                  `json:",omitempty"`
}

func (r fleetDMCutoverRecord) valid() bool {
	witness := r.Witness
	if !validBenchmarkOwner(r.Run, r.Source) || !validBenchmarkOwner(r.AttemptRun, r.AttemptSource) ||
		r.AttemptDispatchSource != "" && (r.AttemptDispatchSource == r.AttemptSource || !validBenchmarkOwner(r.AttemptRun, r.AttemptDispatchSource)) ||
		r.Run == r.AttemptRun && r.Source != r.AttemptSource || r.Run == witness.Stage.AttemptRun ||
		r.AttemptRun == witness.Stage.AttemptRun ||
		!retentionDigest.MatchString(witness.MySQLIdentity) ||
		!stageResourceMatches(witness.Journal, fleetDMStageRecordName, fleetDMCutoverJournalNamespace) ||
		!witness.matchesStagedVolume() ||
		!stageResourceMatches(witness.Original.HelmRelease, fleetDMNamespace, fleetDMNamespace) ||
		!stageResourceMatches(witness.Original.Controller, fleetDMMySQLController, fleetDMNamespace) ||
		!stageResourceMatches(witness.Original.Pod, fleetDMMySQLPod, fleetDMNamespace) || !r.Rebind.valid(r) ||
		!validFleetDMOriginalRecovery(r) {
		return false
	}
	switch r.Phase {
	case "qualified", "pause-requested", "paused", "pod-hold-requested":
		return r.ShutdownRequested == "" && r.ShutdownVerified == "" && r.Copy == (fleetDMCopyCheckpoint{})
	case "stop-requested":
		return r.validShutdownRequest() && r.ShutdownVerified == "" && r.Copy == (fleetDMCopyCheckpoint{})
	case "stop-verified":
		return r.validShutdownReadback() && r.Copy == (fleetDMCopyCheckpoint{})
	case "copy-requested":
		return r.validShutdownReadback() && r.Copy.valid(r.Run)
	case "copy-release-requested", "copy-verified", "copy-detached", "rebind-requested", "release-claims-requested",
		"claims-released", "replacement-requested", "replacement-created", "replacement-bind-requested", "replacement-bound",
		"writer-start-requested", "writer-started", "serving-v2", "helm-resume-requested", "cutover-completed":
		return r.validShutdownReadback() && r.Copy.valid(r.Run) && r.Copy.nextAsset() == ""
	default:
		return false
	}
}

func (r fleetDMCutoverRecord) workflowSource() string {
	if r.AttemptDispatchSource != "" {
		return r.AttemptDispatchSource
	}
	return r.AttemptSource
}

func (r fleetDMCutoverRecord) validShutdownRequest() bool {
	requested, err := time.Parse(time.RFC3339Nano, r.ShutdownRequested)
	started, startErr := time.Parse(time.RFC3339Nano, r.Witness.Original.StartedAt)
	return err == nil && startErr == nil && requested.After(started) && requested.UTC().Format(time.RFC3339Nano) == r.ShutdownRequested
}

func (r fleetDMCutoverRecord) validShutdownReadback() bool {
	verified, err := time.Parse(time.RFC3339Nano, r.ShutdownVerified)
	requested, _ := time.Parse(time.RFC3339Nano, r.ShutdownRequested)
	return r.validShutdownRequest() && err == nil && verified.After(requested) && verified.UTC().Format(time.RFC3339Nano) == r.ShutdownVerified
}

func readFleetDMCutoverRecord(cm object) (fleetDMCutoverRecord, error) {
	var r fleetDMCutoverRecord
	raw := text(cm, "data", "record")
	if !recoveredNativeObject(cm, "v1", "ConfigMap", fleetDMCutoverJournalNamespace) ||
		text(cm, "metadata", "name") != fleetDMCutoverJournalName || len(valueObject(cm, "data")) != 1 ||
		len(raw) > 16<<10 || json.Unmarshal([]byte(raw), &r) != nil || !r.valid() ||
		text(cm, "metadata", "annotations", fleetDMPauseOwner) != r.Run+":"+r.Source {
		return fleetDMCutoverRecord{}, errFleetDMCutoverJournal
	}
	canonical, err := json.Marshal(r)
	if err != nil || string(canonical) != raw {
		return fleetDMCutoverRecord{}, errFleetDMCutoverJournal
	}
	return r, nil
}

func (r fleetDMCutoverRecord) object() (object, error) {
	if !r.valid() {
		return nil, errFleetDMCutoverJournal
	}
	data, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	return object{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": object{"name": fleetDMCutoverJournalName, "namespace": fleetDMCutoverJournalNamespace,
			"annotations": object{fleetDMPauseOwner: r.Run + ":" + r.Source}},
		"data": object{"record": string(data)},
	}, nil
}

func (r fleetDMCutoverRecord) accepts(next fleetDMCutoverRecord) bool {
	if !next.valid() {
		return false
	}
	if next.AttemptRun != r.AttemptRun {
		r.AttemptRun, r.AttemptSource = next.AttemptRun, next.AttemptSource
		r.AttemptDispatchSource = next.AttemptDispatchSource
		return r == next
	}
	if r.Recovery != "" || next.Recovery != "" {
		return r.acceptsOriginalRecovery(next)
	}
	switch r.Phase {
	case "qualified":
		r.Phase = "pause-requested"
	case "pause-requested":
		r.Phase = "paused"
	case "paused":
		r.Phase = "pod-hold-requested"
	case "pod-hold-requested":
		r.Phase = "stop-requested"
		r.ShutdownRequested = next.ShutdownRequested
	case "stop-requested":
		r.Phase = "stop-verified"
		r.ShutdownVerified = next.ShutdownVerified
	case "stop-verified":
		r.Phase = "copy-requested"
		r.Copy.Executor = next.Copy.Executor
	case "copy-requested":
		if next.Phase == "copy-release-requested" {
			r.Phase = next.Phase
		} else if r.Copy.accepts(next.Copy) {
			r.Copy = next.Copy
		} else {
			return false
		}
	case "copy-release-requested":
		r.Phase = "copy-verified"
	case "copy-verified":
		r.Phase = "copy-detached"
	case "copy-detached":
		r.Phase = "rebind-requested"
	case "rebind-requested":
		if next.Phase == "release-claims-requested" {
			r.Phase = next.Phase
		} else if r.Rebind.accepts(next.Rebind) {
			r.Rebind = next.Rebind
		} else {
			return false
		}
	case "release-claims-requested":
		r.Phase = "claims-released"
	case "claims-released":
		r.Phase = "replacement-requested"
	case "replacement-requested":
		r.Phase = "replacement-created"
		r.Rebind.Claim = next.Rebind.Claim
	case "replacement-created":
		r.Phase = "replacement-bind-requested"
	case "replacement-bind-requested":
		r.Phase = "replacement-bound"
	case "replacement-bound":
		r.Phase = "writer-start-requested"
	case "writer-start-requested":
		r.Phase = "writer-started"
	case "writer-started":
		r.Phase = "serving-v2"
	case "serving-v2":
		r.Phase = "helm-resume-requested"
	case "helm-resume-requested":
		r.Phase = "cutover-completed"
	default:
		return false
	}
	return r == next
}

func (c client) advanceFleetDMCutover(ctx context.Context, cm object, next fleetDMCutoverRecord) error {
	prior, err := readFleetDMCutoverRecord(cm)
	if err != nil || !prior.accepts(next) || c.context != "admin@prod" {
		return errors.Join(err, errFleetDMCutoverJournal)
	}
	if err := sourceCurrent(ctx, c.run, next.AttemptSource); err != nil {
		return err
	}
	encoded, err := json.Marshal(next)
	if err != nil {
		return err
	}
	previous := text(cm, "data", "record")
	writeErr := c.patch(ctx, "configmap", fleetDMCutoverJournalNamespace, cm,
		object{"op": "test", "path": "/data/record", "value": previous},
		object{"op": "replace", "path": "/data/record", "value": string(encoded)})
	seen, err := c.get(ctx, "configmap", fleetDMCutoverJournalNamespace, fleetDMCutoverJournalName, false)
	actual, decodeErr := readFleetDMCutoverRecord(seen)
	if err != nil || decodeErr != nil || benchmarkIdentity(seen) != benchmarkIdentity(cm) || actual != next {
		return errors.Join(err, decodeErr, writeErr, errFleetDMCutoverJournal)
	}
	return nil
}

func (c client) pauseFleetDMCutover(ctx context.Context, cm object) error {
	record, err := readFleetDMCutoverRecord(cm)
	if err != nil || record.Phase != "pause-requested" || c.context != "admin@prod" {
		return errors.Join(err, errFleetDMCutoverJournal)
	}
	release, err := c.get(ctx, "helmrelease", fleetDMNamespace, fleetDMNamespace, false)
	if err != nil {
		return err
	}
	original := record.Witness.Original
	if !fleetDMOwnedPause(release, original.HelmRelease, record.Run, record.Source) {
		if record.Witness.RestoredObservation != "" {
			if err := c.recheckFleetDMRecoveredDestination(ctx, record); err != nil {
				return err
			}
		}
		if err := c.verifyFleetDMPrePauseSource(ctx, record); err != nil {
			return err
		}
		if err := c.pauseCurrentFleetDMRelease(ctx, record, release); err != nil {
			return err
		}
	}
	observed, err := readFleetDMMySQLSourceWithPause(ctx, c, &record)
	if err != nil || observed != original {
		return errors.Join(err, errFleetDMMySQLPause)
	}
	record.Phase = "paused"
	return c.advanceFleetDMCutover(ctx, cm, record)
}
