package main

import (
	"context"
	"encoding/json"
	"errors"
)

const corootPrometheusStageRecordName = "longhorn-v2-coroot-prometheus-stage"

type corootPrometheusStageRecord struct {
	Run, Source, AttemptRun, AttemptSource string
	At                                     int64
	Confirmation, Node, ProbeAttempt       string
	Claim, Probe, PV, Volume               benchmarkResource
	Detached                               bool
}

func (r corootPrometheusStageRecord) valid() bool {
	if !validBenchmarkOwner(r.Run, r.Source) || !validBenchmarkOwner(r.AttemptRun, r.AttemptSource) ||
		r.Run == r.AttemptRun && r.Source != r.AttemptSource || !validCorootPrometheusHistoryTime(r.At) ||
		!retentionDigest.MatchString(r.Confirmation) || !inventoryTarget.MatchString(r.Node) {
		return false
	}
	var zero benchmarkResource
	if r.Claim == zero {
		return r.Probe == zero && r.ProbeAttempt == "" && r.PV == zero && r.Volume == zero && !r.Detached
	}
	if !stageResourceMatches(r.Claim, corootPrometheusStageClaimStem+r.Run, corootPrometheusNamespace) {
		return false
	}
	if r.Probe == zero {
		return (r.ProbeAttempt == "" || validBenchmarkOwner(r.ProbeAttempt, r.Source)) &&
			r.PV == zero && r.Volume == zero && !r.Detached
	}
	if !stageResourceMatches(r.Probe, corootPrometheusStageProbeStem+r.Run, corootPrometheusNamespace) ||
		!validBenchmarkOwner(r.ProbeAttempt, r.Source) || r.Probe.UID == r.Claim.UID {
		return false
	}
	if r.PV == zero || r.Volume == zero {
		return r.PV == zero && r.Volume == zero && !r.Detached
	}
	pvName := "pvc-" + r.Claim.UID
	return stageResourceMatches(r.PV, pvName, "") &&
		stageResourceMatches(r.Volume, pvName, "longhorn-system") && r.PV.UID != r.Volume.UID
}

func (r corootPrometheusStageRecord) accepts(next corootPrometheusStageRecord) bool {
	if !r.valid() || !next.valid() {
		return false
	}
	expected := r
	switch {
	case r.AttemptRun != next.AttemptRun:
		expected.AttemptRun, expected.AttemptSource = next.AttemptRun, next.AttemptSource
	case r.Detached:
		return false
	case r.Claim.UID == "":
		if next.Claim.UID == "" {
			return false
		}
		expected.Claim = next.Claim
	case r.ProbeAttempt == "":
		expected.ProbeAttempt = r.AttemptRun
	case r.Probe.UID == "":
		if next.Probe.UID == "" {
			if r.ProbeAttempt == r.AttemptRun {
				return false
			}
			expected.ProbeAttempt = r.AttemptRun
		} else {
			expected.Probe = next.Probe
		}
	case r.PV.UID == "":
		if next.Probe.UID == "" && r.ProbeAttempt != r.AttemptRun {
			expected.Probe, expected.ProbeAttempt = benchmarkResource{}, ""
		} else {
			if next.PV.UID == "" || next.Volume.UID == "" {
				return false
			}
			expected.PV, expected.Volume = next.PV, next.Volume
		}
	default:
		expected.Detached = true
	}
	return expected == next
}

func (r corootPrometheusStageRecord) object() (object, error) {
	if !r.valid() {
		return nil, errCorootPrometheusStage
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	return object{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": object{
			"namespace": "longhorn-system", "name": corootPrometheusStageRecordName,
			"annotations": object{corootPrometheusStageOwner: r.Run + ":" + r.Source},
		},
		"data": object{"record": string(raw)},
	}, nil
}

func readCorootPrometheusStageRecord(cm object) (corootPrometheusStageRecord, error) {
	var r corootPrometheusStageRecord
	raw := text(cm, "data", "record")
	if !recoveredNativeObject(cm, "v1", "ConfigMap", "longhorn-system") ||
		text(cm, "metadata", "name") != corootPrometheusStageRecordName || len(valueObject(cm, "data")) != 1 ||
		len(raw) > 8<<10 || json.Unmarshal([]byte(raw), &r) != nil || !r.valid() ||
		text(cm, "metadata", "annotations", corootPrometheusStageOwner) != r.Run+":"+r.Source {
		return r, errCorootPrometheusStage
	}
	encoded, err := json.Marshal(r)
	if err != nil || string(encoded) != raw {
		return r, errCorootPrometheusStage
	}
	return r, nil
}

func (c client) advanceCorootPrometheusStage(ctx context.Context, cm object, next corootPrometheusStageRecord) error {
	prior, err := readCorootPrometheusStageRecord(cm)
	if err != nil || !prior.accepts(next) {
		return errors.Join(err, errCorootPrometheusStage)
	}
	encoded, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err := sourceCurrent(ctx, c.run, next.AttemptSource); err != nil {
		return err
	}
	writeErr := c.patch(ctx, "configmap", "longhorn-system", cm,
		object{"op": "test", "path": "/data/record", "value": text(cm, "data", "record")},
		object{"op": "replace", "path": "/data/record", "value": string(encoded)})
	seen, err := c.get(ctx, "configmap", "longhorn-system", corootPrometheusStageRecordName, false)
	actual, decodeErr := readCorootPrometheusStageRecord(seen)
	if err != nil || decodeErr != nil || benchmarkIdentity(seen) != benchmarkIdentity(cm) || actual != next {
		return errors.Join(err, decodeErr, writeErr, errCorootPrometheusStage)
	}
	return nil
}
