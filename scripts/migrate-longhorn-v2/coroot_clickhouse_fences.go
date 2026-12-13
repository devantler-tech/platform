package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	corootClickHousePodFenceMessage   = "This ClickHouse member is temporarily fenced during its storage migration"
	corootClickHouseClaimFenceMessage = "This ClickHouse claim can only bind to the prepared Longhorn V2 volume"
)

func corootClickHouseFences(record corootClickHouseRebind, executor string) (object, object, error) {
	claim := record.OriginalClaim.Name
	stage := record.StagedClaim.Name
	if !validBenchmarkOwner(record.Run, record.Source) || record.OriginalClaim.Namespace != corootClickHouseNamespace ||
		(claim != "data-"+corootClickHouseController+"-0" && claim != "data-"+corootClickHouseController+"-1") ||
		!validBenchmarkOwner(record.StageRun, record.Source) || stage != "coroot-clickhouse-v2-data-"+record.StageRun ||
		record.StagedClaim.Namespace != corootClickHouseNamespace || !isolationUID.MatchString(record.StagedClaim.UID) ||
		record.DestinationPV.Name != "pvc-"+record.StagedClaim.UID ||
		!validCorootClickHouseFenceUser(executor) {
		return nil, nil, errCorootClickHouseStorage
	}
	member := strings.TrimPrefix(claim, "data-")
	owner := record.Run + ":" + record.Source
	copyPod := corootClickHouseCopyPrefix + record.Run
	stageVolume := "has(v.persistentVolumeClaim) && v.persistentVolumeClaim.claimName == " + strconv.Quote(stage)
	originalVolume := "has(v.persistentVolumeClaim) && v.persistentVolumeClaim.claimName == " + strconv.Quote(claim)
	stageMount := "has(object.spec.volumes) && object.spec.volumes.exists(v, " + stageVolume + ")"
	copyMounts := "has(object.metadata.name) && object.metadata.name == " + strconv.Quote(copyPod) +
		" && request.userInfo.username == " + strconv.Quote(executor) +
		" && object.spec.volumes.exists_one(v, " + stageVolume + ") && object.spec.volumes.exists_one(v, " + originalVolume + ")"
	podExpression := "(" + corootPodFenceExpression(member, claim, copyPod, executor) +
		") && (!(" + stageMount + ") || (" + copyMounts + "))"
	podFence := corootAdmissionFence("lh-clickhouse-pod-"+record.Run, corootClickHouseCopyOwner, owner, "pods",
		podExpression, corootClickHousePodFenceMessage)
	authorizedClaim := "request.userInfo.username == " + strconv.Quote(executor) + " && " +
		corootClaimBindingExpression(record.DestinationPV.Name)
	claimExpression := "(!has(object.metadata.name) || object.metadata.name != " + strconv.Quote(stage) +
		") && (" + corootClaimFenceExpression(claim, authorizedClaim) + ")"
	claimFence := corootAdmissionFence("lh-clickhouse-pvc-"+record.Run, corootClickHouseCopyOwner, owner, "persistentvolumeclaims",
		claimExpression, corootClickHouseClaimFenceMessage)
	return podFence, claimFence, nil
}

func validCorootClickHouseFenceUser(user string) bool {
	return validCorootKeeperFenceUser(user) && len(user) <= 253 && strings.TrimSpace(user) == user
}

func (j corootClickHouseCutoverJournal) proveFences(ctx context.Context) error {
	r := j.record
	executor, err := corootKeeperFenceUser(ctx, j.client)
	if err != nil || executor != r.FenceUser {
		return errors.Join(err, errCorootClickHouseCutover)
	}
	podPolicy, claimPolicy, err := corootClickHouseFences(r.Rebind, r.FenceUser)
	if err != nil {
		return err
	}
	claimName := r.Rebind.OriginalClaim.Name
	stageName := r.Rebind.StagedClaim.Name
	podProbe := func(claim, name string) object {
		probe := keeperPodProbe(claim)
		valueObject(probe, "metadata")["name"] = name
		return probe
	}
	claimProbe := func(name string) object {
		probe := keeperClaimProbe(name)
		valueObject(probe, "spec", "resources", "requests")["storage"] = corootClickHouseDataSize
		return probe
	}
	const sourceProbe = "coroot-clickhouse-source-fence-probe"
	const stageProbe = "coroot-clickhouse-staged-fence-probe"
	for _, witness := range []struct {
		policy, probe          object
		receipt                benchmarkFenceReceipt
		resource, name, denial string
	}{
		{podPolicy, podProbe(claimName, sourceProbe), r.PodFence, "pods", sourceProbe, corootClickHousePodFenceMessage},
		{podPolicy, podProbe(stageName, stageProbe), r.PodFence, "pods", stageProbe, corootClickHousePodFenceMessage},
		{claimPolicy, claimProbe(claimName), r.ClaimFence, "persistentvolumeclaims", claimName, corootClickHouseClaimFenceMessage},
		{claimPolicy, claimProbe(stageName), r.ClaimFence, "persistentvolumeclaims", stageName, corootClickHouseClaimFenceMessage},
	} {
		name := text(witness.policy, "metadata", "name")
		apiPath := "/api/v1/namespaces/" + corootClickHouseNamespace + "/" + witness.resource
		err := waitReadyWithin(ctx, 75*time.Second, func(ctx context.Context) error {
			return proveReferenceFenceOnServingAPIs(ctx, j.client, r.AttemptSource, "", witness.policy, witness.receipt,
				func(ctx context.Context, c *http.Client, endpoint *url.URL) error {
					code, raw, err := benchmarkAdmissionRequest(ctx, c, endpoint, apiPath, http.MethodPost, "application/json", witness.probe)
					if err != nil {
						return err
					}
					if !benchmarkDenialMatches(code, raw, "", witness.resource, witness.name, name, name, witness.denial) {
						return fmt.Errorf("a serving API did not prove the ClickHouse %s fence (HTTP %d)", witness.resource, code)
					}
					return nil
				})
		})
		if err != nil {
			return errors.Join(err, errCorootClickHouseCutover)
		}
	}
	return nil
}
