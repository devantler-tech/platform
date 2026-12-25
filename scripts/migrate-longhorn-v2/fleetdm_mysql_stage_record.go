package main

import (
	"context"
	"encoding/json"
	"errors"
)

const fleetDMStageRecordName = "longhorn-v2-fleetdm-mysql-stage"

type fleetDMStageRecord struct {
	Run, Source, AttemptRun, AttemptSource string
	Confirmation, Node, Phase, ProbeRun    string
	Claim, Probe, PV, Volume               benchmarkResource
}

func (r fleetDMStageRecord) valid() bool {
	if !validBenchmarkOwner(r.Run, r.Source) || !validBenchmarkOwner(r.AttemptRun, r.AttemptSource) ||
		r.Run == r.AttemptRun && r.Source != r.AttemptSource || !retentionDigest.MatchString(r.Confirmation) ||
		!inventoryTarget.MatchString(r.Node) {
		return false
	}
	var zero benchmarkResource
	claim := stageResourceMatches(r.Claim, fleetDMStageClaimStem+r.Run, fleetDMNamespace)
	probe := stageResourceMatches(r.Probe, fleetDMStageProbeStem+r.Run, fleetDMNamespace) &&
		validBenchmarkOwner(r.ProbeRun, r.Source)
	pvName := "pvc-" + r.Claim.UID
	verified := stageResourceMatches(r.PV, pvName, "") && stageResourceMatches(r.Volume, pvName, "longhorn-system")
	switch r.Phase {
	case "claim-requested":
		return r.Claim == zero && r.Probe == zero && r.ProbeRun == "" && r.PV == zero && r.Volume == zero
	case "probe-requested":
		return claim && r.Probe == zero && r.ProbeRun == "" && r.PV == zero && r.Volume == zero
	case "probe-started":
		return claim && probe && r.PV == zero && r.Volume == zero
	case "reservation-verified", "staged-detached":
		return claim && probe && verified && r.PV.UID != r.Volume.UID
	default:
		return false
	}
}

func readFleetDMStageRecord(cm object) (fleetDMStageRecord, error) {
	var r fleetDMStageRecord
	raw := text(cm, "data", "record")
	if !recoveredNativeObject(cm, "v1", "ConfigMap", "longhorn-system") ||
		text(cm, "metadata", "name") != fleetDMStageRecordName || len(valueObject(cm, "data")) != 1 ||
		len(raw) > 8<<10 || json.Unmarshal([]byte(raw), &r) != nil || !r.valid() ||
		text(cm, "metadata", "annotations", fleetDMStageOwner) != r.Run+":"+r.Source {
		return fleetDMStageRecord{}, errFleetDMStage
	}
	canonical, err := json.Marshal(r)
	if err != nil || string(canonical) != raw {
		return fleetDMStageRecord{}, errFleetDMStage
	}
	return r, nil
}

func (r fleetDMStageRecord) object() (object, error) {
	if !r.valid() {
		return nil, errFleetDMStage
	}
	body, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	return object{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": object{
			"namespace": "longhorn-system", "name": fleetDMStageRecordName,
			"annotations": object{fleetDMStageOwner: r.Run + ":" + r.Source},
		},
		"data": object{"record": string(body)},
	}, nil
}

func (r fleetDMStageRecord) accepts(next fleetDMStageRecord) bool {
	if !next.valid() || next.Run != r.Run || next.Source != r.Source || next.Confirmation != r.Confirmation ||
		next.Node != r.Node || r.Claim.UID != "" && next.Claim != r.Claim ||
		r.PV.UID != "" && (next.PV != r.PV || next.Volume != r.Volume) {
		return false
	}
	if next.AttemptRun != r.AttemptRun {
		adopted := r
		adopted.AttemptRun, adopted.AttemptSource = next.AttemptRun, next.AttemptSource
		if r.Phase == "probe-requested" && next.Phase == "probe-started" && next.ProbeRun == r.AttemptRun {
			adopted.Probe, adopted.ProbeRun, adopted.Phase = next.Probe, next.ProbeRun, next.Phase
		}
		return next == adopted
	}
	if next.AttemptSource != r.AttemptSource {
		return false
	}
	switch r.Phase {
	case "claim-requested":
		return next.Phase == "probe-requested"
	case "probe-requested":
		return next.Phase == "probe-started" && next.ProbeRun == next.AttemptRun
	case "probe-started":
		if next.Phase == "probe-requested" {
			return r.ProbeRun != r.AttemptRun
		}
		return next.Phase == "reservation-verified" && next.Probe == r.Probe && next.ProbeRun == r.ProbeRun
	case "reservation-verified":
		return next.Phase == "staged-detached" && next.Probe == r.Probe && next.ProbeRun == r.ProbeRun
	default:
		return false
	}
}

func (c client) advanceFleetDMStage(ctx context.Context, source string, cm object, next fleetDMStageRecord) error {
	prior, err := readFleetDMStageRecord(cm)
	if err != nil || !prior.accepts(next) || next.AttemptSource != source {
		return errors.Join(err, errFleetDMStage)
	}
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return err
	}
	body, err := json.Marshal(next)
	if err != nil {
		return err
	}
	writeErr := c.patch(ctx, "configmap", "longhorn-system", cm,
		object{"op": "test", "path": "/data/record", "value": text(cm, "data", "record")},
		object{"op": "replace", "path": "/data/record", "value": string(body)})
	seen, err := c.get(ctx, "configmap", "longhorn-system", fleetDMStageRecordName, false)
	actual, decodeErr := readFleetDMStageRecord(seen)
	if err != nil || decodeErr != nil || benchmarkIdentity(seen) != benchmarkIdentity(cm) || actual != next {
		return errors.Join(err, decodeErr, writeErr, errFleetDMStage)
	}
	return nil
}
