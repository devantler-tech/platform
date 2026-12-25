package main

import (
	"context"
	"errors"
	"strconv"
	"time"
)

func (j *corootClickHouseCutoverJournal) activateReplacement(ctx context.Context, disks []cnpgRecoveryDiskBinding) error {
	r := j.record
	if j.client.context != "admin@prod" {
		return errCorootClickHouseCutover
	}
	podFence, claimFence, err := corootClickHouseFences(r.Rebind, r.FenceUser)
	if err != nil {
		return err
	}
	if r.Phase == "destination-bound" {
		if err := j.proveFences(ctx); err != nil {
			return err
		}
		if err := j.verifyServingPeer(ctx); err != nil {
			return err
		}
		r.Phase = "member-release-requested"
		if err := j.advance(ctx, r); err != nil {
			return err
		}
	}
	if r.Phase == "member-release-requested" {
		if err := j.verifyServingPeer(ctx); err != nil {
			return err
		}
		if _, err := j.readBoundReplacement(ctx); err != nil {
			return err
		}
		if err := removeOwnedStorageFence(ctx, j.client, r.AttemptSource, podFence, r.PodFence, corootClickHouseCopyOwner); err != nil {
			return err
		}
		r.Phase = "member-released"
		if err := j.advance(ctx, r); err != nil {
			return err
		}
	}
	if r.Phase == "member-released" {
		if err := waitReadyWithin(ctx, 10*time.Minute, func(ctx context.Context) error {
			serving, err := j.verifyReplacementStorageAndSQL(ctx, disks)
			if err == nil {
				r.Serving = serving
			}
			return err
		}); err != nil {
			return err
		}
		r.Phase = "replacement-verified"
		if err := j.advance(ctx, r); err != nil {
			return err
		}
	}
	if r.Phase != "replacement-verified" {
		return errCorootClickHouseCutover
	}
	serving, err := j.verifyReplacementStorageAndSQL(ctx, disks)
	if err != nil {
		return err
	}
	if serving != r.Serving {
		next, err := r.withRecoveredReplacementPod(serving)
		if err != nil {
			return err
		}
		if err := j.write(ctx, next); err != nil {
			return err
		}
		r = j.record
		confirmed, err := j.verifyReplacementStorageAndSQL(ctx, disks)
		if err != nil || confirmed != r.Serving {
			return errors.Join(err, errCorootClickHouseCutover)
		}
	}
	if err := removeOwnedStorageFence(ctx, j.client, r.AttemptSource, claimFence, r.ClaimFence, corootClickHouseCopyOwner); err != nil {
		return err
	}
	r.Phase = "complete"
	return j.advance(ctx, r)
}

func (j corootClickHouseCutoverJournal) readBoundReplacement(ctx context.Context) (object, error) {
	r := j.record
	binding := r.Rebind
	claim, err := j.client.get(ctx, "persistentvolumeclaim", corootClickHouseNamespace, r.Replacement.Name, false)
	if err != nil || benchmarkIdentity(claim) != r.Replacement || !binding.matchesReplacementClaim(claim) ||
		text(claim, "status", "phase") != "Bound" || text(claim, "status", "capacity", "storage") != corootClickHouseDataSize {
		return nil, errors.Join(err, errCorootClickHouseCutover)
	}
	destination, err := j.client.get(ctx, "persistentvolume", "", binding.DestinationPV.Name, false)
	if err != nil || text(destination, "status", "phase") != "Bound" ||
		!keeperRetainedPVBinding(destination, binding.DestinationPV, r.Replacement, "longhorn-v2", "driver.longhorn.io", binding.Destination.Name) {
		return nil, errors.Join(err, errCorootClickHouseCutover)
	}
	original, err := j.client.get(ctx, "persistentvolume", "", binding.OriginalPV.Name, false)
	if err != nil || !keeperReleasedPV(original, binding.OriginalPV, binding.OriginalClaim, "hcloud", hetznerCSIDriver, binding.ProviderID) {
		return nil, errors.Join(err, errCorootClickHouseCutover)
	}
	attachments, err := j.client.list(ctx, "volumeattachments.storage.k8s.io", "")
	if err != nil {
		return nil, err
	}
	for _, attachment := range attachments {
		if text(attachment, "spec", "source", "persistentVolumeName") == binding.OriginalPV.Name {
			return nil, errCorootClickHouseCutover
		}
	}
	if err := j.verifyProviderDetached(ctx); err != nil {
		return nil, err
	}
	return claim, nil
}

func (j corootClickHouseCutoverJournal) readServingReplacement(ctx context.Context, disks []cnpgRecoveryDiskBinding) (corootClickHouseSource, error) {
	var none corootClickHouseSource
	r := j.record
	before := r.Stage.Before
	original := before.Members[r.Stage.Ordinal]
	peer := r.servingPeer()
	pod, err := j.client.get(ctx, "pod", corootClickHouseNamespace, original.Pod.Name, false)
	if err != nil || !corootClickHousePodUsesSource(pod, before.Controller, before.Revision, original.Pod.Name, r.Replacement.Name) {
		return none, errors.Join(err, errCorootClickHouseCutover)
	}
	id, node := benchmarkIdentity(pod), text(pod, "spec", "nodeName")
	process, running := corootClickHouseContainerProcess(pod)
	if !running || id.UID == original.Pod.UID || node == peer.Node {
		return none, errCorootClickHouseCutover
	}
	claim, err := j.readBoundReplacement(ctx)
	if err != nil {
		return none, err
	}
	pv, volume, err := readQualifiedV2Attachment(ctx, j.client, claim, node, corootClickHouseNamespace, corootClickHouseDataSize,
		strconv.FormatUint(35*recoveryGiB, 10), disks, errCorootClickHouseCutover)
	if err != nil || pv != r.Rebind.DestinationPV || volume != r.Rebind.Destination {
		return none, errors.Join(err, errCorootClickHouseCutover)
	}
	return corootClickHouseSource{Pod: id, Node: node, Process: process}, nil
}

func readCompletedClickHouseCutover(ctx context.Context, c client, ordinal int) (corootClickHouseCutoverRecord, benchmarkResource, error) {
	name := "longhorn-v2-coroot-clickhouse-cutover-" + strconv.Itoa(ordinal)
	cm, err := c.get(ctx, "configmap", "longhorn-system", name, false)
	if err != nil {
		return corootClickHouseCutoverRecord{}, benchmarkResource{}, errCorootClickHouseCutover
	}
	record, err := readCorootClickHouseCutoverRecord(cm)
	if err != nil || record.Phase != "complete" || record.Rollback != "" || record.Stage.Ordinal != ordinal {
		return corootClickHouseCutoverRecord{}, benchmarkResource{}, errCorootClickHouseCutover
	}
	return record, benchmarkIdentity(cm), nil
}

// proveClickHouseV2Cutover checks once, before a member is relied on, that the
// run behind its cutover receipt succeeded. A finished run cannot change, and
// every later read compares the member with this binding. So the waits that run
// while the other member is stopped need only the cluster, not GitHub.
func proveClickHouseV2Cutover(ctx context.Context, c client, member corootClickHouseV2Binding, ordinal int) error {
	record, receipt, err := readCompletedClickHouseCutover(ctx, c, ordinal)
	if err != nil || receipt != member.Cutover || record.Replacement != member.Claim {
		return errCorootClickHouseCutover
	}
	finished, err := readFinishedMigrationRunAttempt(ctx, c, record.AttemptRun, record.attemptWorkflowSource(), true)
	if err != nil || finished.Conclusion != "success" {
		return errCorootClickHouseCutover
	}
	return nil
}

func readExistingClickHouseV2Member(ctx context.Context, c client, controller benchmarkResource, claim object,
	node string, ordinal int, disks []cnpgRecoveryDiskBinding) (corootClickHouseV2Binding, error) {
	var none corootClickHouseV2Binding
	record, receipt, err := readCompletedClickHouseCutover(ctx, c, ordinal)
	if err != nil || record.Stage.Before.Controller != controller || record.Replacement != benchmarkIdentity(claim) {
		return none, errCorootClickHouseCutover
	}
	pv, volume, err := readQualifiedV2Attachment(ctx, c, claim, node, corootClickHouseNamespace, corootClickHouseDataSize,
		strconv.FormatUint(35*recoveryGiB, 10), disks, errCorootClickHouseCutover)
	if err != nil || pv != record.Rebind.DestinationPV || volume != record.Rebind.Destination {
		return none, errCorootClickHouseCutover
	}
	binding := corootClickHouseV2Binding{Claim: record.Replacement, PV: pv, Volume: volume, Cutover: receipt}
	if !binding.valid(record.Serving.Name, ordinal) {
		return none, errCorootClickHouseCutover
	}
	return binding, nil
}

func (j corootClickHouseCutoverJournal) verifyReplacementStorageAndSQL(ctx context.Context, disks []cnpgRecoveryDiskBinding) (benchmarkResource, error) {
	var none benchmarkResource
	r := j.record
	if err := j.verifyServingPeer(ctx); err != nil {
		return none, err
	}
	replacement, err := j.readServingReplacement(ctx, disks)
	if err != nil {
		return none, err
	}
	before := r.Stage.Before
	before.Members[r.Stage.Ordinal] = replacement
	before.Members[1-r.Stage.Ordinal] = r.servingPeer()
	budget, err := readCorootClickHouseBudget(ctx, j.client, before)
	if err != nil || budget != r.Stage.Budget {
		return none, errors.Join(err, errCorootClickHouseCutover)
	}
	var members [2]string
	var tables [2][]corootClickHouseTable
	var replicas [2][]corootClickHouseReplica
	for i := range before.Members {
		members[i] = before.Members[i].Pod.Name
	}
	for i, member := range before.Members {
		raw, err := j.client.readCorootClickHouseCatalog(ctx, member, corootClickHouseTablesQuery)
		if err != nil {
			return none, err
		}
		tables[i], err = readClickHouseStorageRows[corootClickHouseTable](raw)
		if err != nil {
			return none, err
		}
		replicas[i], err = j.client.readCorootClickHouseReplicas(ctx, member, members, "")
		if err != nil {
			return none, err
		}
	}
	if _, err := classifyCorootClickHouseStorage(members, tables, replicas); err != nil {
		return none, err
	}
	after, err := j.readServingReplacement(ctx, disks)
	if err != nil || after != replacement {
		return none, errors.Join(err, errCorootClickHouseCutover)
	}
	if err := j.verifyServingPeer(ctx); err != nil {
		return none, err
	}
	return replacement.Pod, nil
}
