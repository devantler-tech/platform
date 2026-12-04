package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
)

var errFleetDMMySQLCutoverSource = errors.New("the exact serving Fleet MySQL source and completed V2 stage are unverified")

type fleetDMMySQLCutoverSource struct {
	Original      fleetDMMySQLSource
	Stage         fleetDMStageRecord
	Journal       benchmarkResource
	MySQLIdentity string
}

func bindFleetDMMySQLCutoverSource(ctx context.Context, c client, run, source, stageRun, stageSource string) (fleetDMMySQLCutoverSource, error) {
	var none fleetDMMySQLCutoverSource
	if c.context != "admin@prod" || !validBenchmarkOwner(run, source) || !validBenchmarkOwner(stageRun, stageSource) || run == stageRun {
		return none, errFleetDMMySQLCutoverSource
	}
	cm, err := c.get(ctx, "configmap", "longhorn-system", fleetDMStageRecordName, false)
	if err != nil {
		return none, err
	}
	stage, err := readFleetDMStageRecord(cm)
	if err != nil || stage.Phase != "staged-detached" || stage.AttemptRun != stageRun || stage.AttemptSource != stageSource {
		return none, errors.Join(err, errFleetDMMySQLCutoverSource)
	}
	completed, err := readFinishedMigrationRun(ctx, c, stageRun, stageSource)
	if err != nil || completed.Attempt != 1 || completed.Conclusion != "success" {
		return none, errors.Join(err, errFleetDMMySQLCutoverSource)
	}
	if err := c.verifyFleetDMStageDetached(ctx, stage); err != nil {
		return none, err
	}
	original, confirmation, server, err := readFleetDMMySQLObservationScope(ctx, c, source)
	if err != nil || !stage.matchesCutoverSource(original, confirmation) {
		return none, errors.Join(err, errFleetDMMySQLCutoverSource)
	}
	current, err := c.get(ctx, "configmap", "longhorn-system", fleetDMStageRecordName, false)
	if err != nil || benchmarkIdentity(current) != benchmarkIdentity(cm) ||
		text(current, "metadata", "resourceVersion") != text(cm, "metadata", "resourceVersion") ||
		text(current, "data", "record") != text(cm, "data", "record") || sourceCurrent(ctx, c.run, source) != nil {
		return none, errors.Join(err, errFleetDMMySQLCutoverSource)
	}
	return fleetDMMySQLCutoverSource{Original: original, Stage: stage, Journal: benchmarkIdentity(cm), MySQLIdentity: fleetDMMySQLIdentityDigest(server)}, nil
}

func fleetDMMySQLIdentityDigest(server string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(server)))
}

func (r fleetDMStageRecord) matchesCutoverSource(original fleetDMMySQLSource, confirmation string) bool {
	source := original.Volume
	return r.Phase == "staged-detached" && r.valid() && original.Node == r.Node &&
		confirmation == r.Confirmation && source.Namespace == fleetDMNamespace &&
		source.Claim == fleetDMMySQLClaim && isolationUID.MatchString(source.ClaimUID) && source.ClaimUID != r.Claim.UID &&
		source.PV != "" && source.PV != r.PV.Name && isolationUID.MatchString(source.PVUID) && source.PVUID != r.PV.UID &&
		source.RequestedBytes == 20*recoveryGiB
}
