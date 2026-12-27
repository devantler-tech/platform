package main

import (
	"context"
	"errors"
	"strconv"
)

func readCorootClickHouseCutoverPlan(ctx context.Context, c client, run, source string, ordinal int, confirmation string,
	disks ...cnpgRecoveryDiskBinding) (corootClickHouseCutoverRecord, error) {
	var none corootClickHouseCutoverRecord
	if c.context != "admin@prod" || !validBenchmarkOwner(run, source) || ordinal < 0 || ordinal > 1 ||
		!retentionDigest.MatchString(confirmation) {
		return none, errCorootClickHouseCutover
	}
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return none, err
	}
	stageName := "longhorn-v2-coroot-clickhouse-" + strconv.Itoa(ordinal)
	cm, err := c.get(ctx, "configmap", "longhorn-system", stageName, false)
	if err != nil {
		return none, err
	}
	stage, err := readCorootClickHouseStageRecord(cm, stageName)
	if err != nil || stage.Phase != "staged-detached" || stage.Ordinal != ordinal || stage.Confirmation != confirmation ||
		previousRunCompleted(ctx, c, stage.AttemptRun, stage.AttemptSource) != nil {
		return none, errors.Join(err, errCorootClickHouseCutover)
	}
	if err := verifyLonghornV2RetainClass(ctx, c); err != nil {
		return none, err
	}
	member := stage.Before.Members[ordinal]
	if err := verifyKeeperCopyHostname(ctx, c, member.Node); err != nil {
		return none, err
	}
	staging := corootClickHouseStage{c: c, source: source, cm: cm, record: stage, disks: disks}
	if err := staging.finish(ctx, member.Node, corootClickHouseStagingClaim(stage.Run, stage.Source)); err != nil {
		return none, err
	}
	controller, err := c.get(ctx, "statefulset", corootClickHouseNamespace, stage.Before.Controller.Name, false)
	if err != nil || benchmarkIdentity(controller) != stage.Before.Controller {
		return none, errors.Join(err, errCorootClickHouseCutover)
	}
	coroot, err := c.get(ctx, "coroots.coroot.com", corootClickHouseNamespace, "coroot", false)
	if err != nil || !corootClickHouseControllerOwnedBy(controller, coroot) {
		return none, errors.Join(err, errCorootClickHouseCutover)
	}
	executor, err := corootKeeperFenceUser(ctx, c)
	if err != nil {
		return none, err
	}
	return newCorootClickHouseCutoverRecord(run, source, executor, stage, benchmarkIdentity(coroot))
}

func corootClickHouseControllerOwnedBy(sts, coroot object) bool {
	if !recoveredNativeObject(sts, "apps/v1", "StatefulSet", corootClickHouseNamespace) ||
		!recoveredNativeObject(coroot, "coroot.com/v1", "Coroot", corootClickHouseNamespace) ||
		text(coroot, "metadata", "name") != "coroot" {
		return false
	}
	owners, _ := value(sts, "metadata", "ownerReferences").([]any)
	if len(owners) != 1 {
		return false
	}
	owner, _ := owners[0].(object)
	return text(owner, "apiVersion") == "coroot.com/v1" && text(owner, "kind") == "Coroot" &&
		text(owner, "name") == "coroot" && text(owner, "uid") == text(coroot, "metadata", "uid") &&
		value(owner, "controller") == true
}
