package main

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
)

const (
	corootApplicationStageOperation = "stage-coroot-v2-application"
	corootApplicationRecoverStage   = "recover-coroot-v2-application-stage"
)

var errCorootApplicationStage = errors.New("the Coroot application V2 destination reservation is unverified")

type corootApplicationStageRecord struct {
	Run, Source, Confirmation, Phase string
	AttemptRun, AttemptSource        string
	Before                           corootApplicationSources
	Ordinal                          int
	Claim, Pod, PV, Volume           benchmarkResource
	FreeBytes                        uint64
	RecoveredFrom                    string `json:",omitempty"`
}

func authorizeCorootApplicationStage(getenv func(string) string, operation string) (int, string, error) {
	input, err := authorizeCorootKeeperOperation(getenv, operation)
	if err != nil || input.Ordinal < 0 || input.Ordinal > 1 ||
		operation != corootApplicationStageOperation && operation != corootApplicationRecoverStage {
		return 0, "", errors.Join(err, errCorootApplicationStage)
	}
	return input.Ordinal, input.Digest, nil
}

func (r corootApplicationStageRecord) name() string {
	return "longhorn-v2-coroot-app-" + strconv.Itoa(r.Ordinal)
}

func (r corootApplicationStageRecord) matchesSourceLineage(current corootApplicationSources) bool {
	for i := range current.Members {
		current.Members[i].Source.ClaimVersion = r.Before.Members[i].Source.ClaimVersion
		current.Members[i].Source.PVVersion = r.Before.Members[i].Source.PVVersion
	}
	return r.Before == current
}

func (r corootApplicationStageRecord) validate() bool {
	digest, err := corootApplicationScope(r.Before)
	if err != nil || digest != r.Confirmation || r.Ordinal < 0 || r.Ordinal > 1 ||
		!validBenchmarkOwner(r.Run, r.Source) || !validBenchmarkOwner(r.AttemptRun, r.AttemptSource) ||
		r.Run == r.AttemptRun && r.Source != r.AttemptSource ||
		r.RecoveredFrom != "" && !retentionDigest.MatchString(r.RecoveredFrom) {
		return false
	}
	before := r.Before
	if !stageResourceMatches(before.Controller, corootApplication, corootApplicationNamespace) ||
		!stageResourceMatches(before.Budget, corootApplication, corootApplicationNamespace) ||
		!stageResourceMatches(before.Service, corootApplication, corootApplicationNamespace) ||
		!providerStatsWorker.MatchString(before.Members[r.Ordinal].Node.Name) {
		return false
	}
	var empty benchmarkResource
	claim := stageResourceMatches(r.Claim, corootApplicationStageClaimPrefix+r.Run, corootApplicationNamespace)
	pod := stageResourceMatches(r.Pod, "coroot-app-stage-"+r.AttemptRun, corootApplicationNamespace)
	if r.Claim.UID != "" && r.Claim.UID == r.Pod.UID {
		return false
	}
	switch r.Phase {
	case "claim-create-requested":
		return r.Claim == empty && r.Pod == empty && r.PV == empty && r.Volume == empty && r.FreeBytes == 0 && r.RecoveredFrom == ""
	case "probe-create-requested":
		return claim && r.Pod == empty && r.PV == empty && r.Volume == empty && r.FreeBytes == 0
	case "probe-started":
		return claim && pod && r.PV == empty && r.Volume == empty && r.FreeBytes == 0
	case "reservation-verified", "staged-detached":
		pv := "pvc-" + r.Claim.UID
		return claim && pod && stageResourceMatches(r.PV, pv, "") && stageResourceMatches(r.Volume, pv, "longhorn-system") &&
			r.PV.UID != r.Volume.UID && r.FreeBytes > 0 && r.FreeBytes <= 10*recoveryGiB
	}
	return false
}

func readCorootApplicationStageRecord(cm object, name string) (corootApplicationStageRecord, error) {
	var r corootApplicationStageRecord
	raw := text(cm, "data", "record")
	if !recoveredNativeObject(cm, "v1", "ConfigMap", "longhorn-system") || text(cm, "metadata", "name") != name ||
		len(raw) > 16<<10 || len(valueObject(cm, "data")) != 1 || json.Unmarshal([]byte(raw), &r) != nil ||
		!r.validate() || r.name() != name || text(cm, "metadata", "annotations", corootApplicationCopyOwner) != r.Run+":"+r.Source {
		return r, errCorootApplicationStage
	}
	actual, err := json.Marshal(r)
	if err != nil || string(actual) != raw {
		return r, errCorootApplicationStage
	}
	return r, nil
}

type corootApplicationStage struct {
	c      client
	source string
	cm     object
	record corootApplicationStageRecord
}

func (r corootApplicationStageRecord) canAdvance(next corootApplicationStageRecord) bool {
	if !next.validate() || next.name() != r.name() || next.Run != r.Run || next.Source != r.Source ||
		next.Before != r.Before || next.Confirmation != r.Confirmation || next.RecoveredFrom != r.RecoveredFrom {
		return false
	}
	sameAttempt := next.AttemptRun == r.AttemptRun && next.AttemptSource == r.AttemptSource
	switch r.Phase {
	case "claim-create-requested":
		return next.Phase == "probe-create-requested"
	case "probe-create-requested":
		return next.Claim == r.Claim && (next.Phase == "probe-started" && sameAttempt ||
			next.Phase == "probe-create-requested" && next.AttemptRun != r.AttemptRun)
	case "probe-started":
		return next.Claim == r.Claim && (next.Phase == "reservation-verified" && sameAttempt && next.Pod == r.Pod ||
			next.Phase == "probe-create-requested" && next.AttemptRun != r.AttemptRun)
	case "reservation-verified":
		verified := r
		verified.Phase = "staged-detached"
		return next == verified
	}
	return false
}

func (s *corootApplicationStage) advance(ctx context.Context, next corootApplicationStageRecord) error {
	if !s.record.canAdvance(next) {
		return errCorootApplicationStage
	}
	return s.writeRecord(ctx, next)
}

func (s *corootApplicationStage) writeRecord(ctx context.Context, next corootApplicationStageRecord) error {
	current, err := s.c.get(ctx, "configmap", "longhorn-system", s.record.name(), false)
	if err != nil || benchmarkIdentity(current) != benchmarkIdentity(s.cm) {
		return errors.Join(err, errCorootApplicationStage)
	}
	prior, err := readCorootApplicationStageRecord(current, s.record.name())
	if err != nil || prior != s.record {
		return errors.Join(err, errCorootApplicationStage)
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err := sourceCurrent(ctx, s.c.run, s.source); err != nil {
		return err
	}
	if err := s.c.patch(ctx, "configmap", "longhorn-system", current,
		object{"op": "test", "path": "/data/record", "value": text(current, "data", "record")},
		object{"op": "replace", "path": "/data/record", "value": string(raw)}); err != nil {
		return err
	}
	s.record = next
	return nil
}
