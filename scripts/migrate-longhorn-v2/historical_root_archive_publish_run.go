package main

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/devantler-tech/platform/internal/longhorninventory"
)

const (
	publishHistoricalRootOperation = "publish-longhorn-v1-root-snapshot"
	historicalRootRestoreWorker    = "prod-worker-2"
)

func runHistoricalRootPublication(ctx context.Context, c client, run, source string, input historicalRootArchiveInput) error {
	if !validBenchmarkOwner(run, source) || run == input.Run || !validFleetDMAppliedDigest(input.Artifact) {
		return errHistoricalRootPublication
	}
	ctx, cancel := context.WithTimeout(ctx, 32*time.Minute)
	defer cancel()
	staged, err := readHistoricalRootStagedArchive(ctx, c, source, input.Run, input.Source)
	if err != nil {
		return err
	}
	guard := func(ctx context.Context) error {
		d := staged.Destination
		if sourceCurrent(ctx, c.run, source) != nil || c.verifyStorageMigrationRelease(ctx, input.Artifact) != nil {
			return errHistoricalRootPublication
		}
		seen, err := c.get(ctx, "configmap", d.Assets.scope(), historicalRootStagedName, false)
		if err != nil || benchmarkIdentity(seen) != staged.Receipt || !matchHistoricalRootStageRecord(seen, d.stagedRecord(staged.Proof)) {
			return errHistoricalRootPublication
		}
		return nil
	}
	d := staged.Destination
	capacity, err := (temporaryV2Activation{c: c, source: source, owner: run, pools: c.inventoryPools}).observeRecoveryStorage(ctx, nil)
	if err != nil {
		return err
	}
	staged.Destination.Disks = capacity.Disks
	var pods [2]benchmarkResource
	for index, step := range []historicalRootArchiveMount{
		{Node: d.Assets.node, Name: "historical-root-publisher-" + run, Mode: "publish", Verdict: "PUBLISHED"},
		{Node: historicalRootRestoreWorker, Name: "historical-root-reader-" + run, Mode: "verify", Verdict: "REOPENED", ReadOnly: true},
	} {
		pods[index], err = staged.runMount(ctx, c, source, step, guard)
		if err != nil {
			return err
		}
	}
	if pods[0].UID == pods[1].UID {
		return errHistoricalRootPublication
	}
	if err := guard(ctx); err != nil {
		return err
	}
	if err := staged.recordReopened(ctx, c, run, source, pods); err != nil {
		return err
	}
	fmt.Printf("HISTORICAL_ROOT_ARCHIVE=REOPENED engine=v2 attachment=DETACHED run=%s binding_sha256=%s\n", run, staged.Proof.Binding)
	return nil
}

type historicalRootArchiveMount struct {
	Node, Name, Mode, Verdict string
	ReadOnly                  bool
}

func (s historicalRootStagedArchive) runMount(ctx context.Context, c client, source string, step historicalRootArchiveMount,
	guard func(context.Context) error,
) (benchmarkResource, error) {
	var zero benchmarkResource
	d := s.Destination
	a := d.Assets
	if err := guard(ctx); err != nil {
		return zero, err
	}
	if err := d.detached(ctx, c); err != nil {
		return zero, err
	}
	if err := verifyKeeperCopyHostname(ctx, c, step.Node); err != nil {
		return zero, err
	}
	mountAssets := a
	mountAssets.node = step.Node
	desired := historicalRootMountPod(mountAssets, step.Name, step.ReadOnly)
	created, err := c.create(ctx, source, desired)
	if err != nil {
		return zero, errHistoricalRootPublication
	}
	id := benchmarkIdentity(created)
	if !stageResourceMatches(id, step.Name, a.scope()) || id.UID == d.Pod.UID {
		return zero, errHistoricalRootPublication
	}
	observe := func(ctx context.Context) (recoveryCiliumDatapath, error) {
		return d.observeMount(ctx, c, s.Proof, step.Node, desired, id)
	}
	var before recoveryCiliumDatapath
	if err := waitReadyWithin(ctx, 4*time.Minute, func(ctx context.Context) error {
		var err error
		before, err = observe(ctx)
		return err
	}); err != nil {
		return zero, err
	}
	if err := guard(ctx); err != nil {
		return zero, err
	}
	execCtx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	output, err := c.run(execCtx, nil, "kubectl", "--context=admin@prod", "--request-timeout=225s",
		"exec", "--namespace="+a.scope(), id.Name, "--container=archive", "--pod-running-timeout=20s",
		"--", "/bin/bash", "/receiver/archive.sh", step.Mode, s.Proof.Binding, s.Proof.Digest)
	expected := fmt.Sprintf("HISTORICAL_ROOT_STREAM=%s bytes=%d binding_sha256=%s image_sha256=%s\n",
		step.Verdict, longhorninventory.HistoricalRootBytes, s.Proof.Binding, s.Proof.Digest)
	if err != nil || string(output) != expected {
		return zero, errHistoricalRootPublication
	}
	after, err := observe(ctx)
	if err != nil || !sameStorageCopyIsolation(before, after) {
		return zero, errHistoricalRootPublication
	}
	if err := c.removeReleasedV1ArchivePod(ctx, a, source, id); err != nil {
		return zero, err
	}
	if err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		return d.detached(ctx, c)
	}); err != nil {
		return zero, err
	}
	return id, nil
}

func (s historicalRootStagedArchive) recordReopened(ctx context.Context, c client, run, source string, pods [2]benchmarkResource) error {
	a := s.Destination.Assets
	name := "historical-root-reopened-" + run
	desired := object{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": a.metadata(name), "immutable": true,
		"data": object{
			"binding": s.Proof.Binding, "digest": s.Proof.Digest, "stage-receipt-uid": s.Receipt.UID,
			"volume-uid": s.Destination.V2.UID, "workflow-run": run, "source": source, "reader": historicalRootRestoreWorker,
			"publisher-pod-uid": pods[0].UID, "reader-pod-uid": pods[1].UID,
		},
	}
	created, writeErr := c.create(ctx, source, desired)
	seen, err := c.get(ctx, "configmap", a.scope(), name, false)
	if err != nil || !recoveredNativeObject(seen, "v1", "ConfigMap", a.scope()) ||
		text(seen, "metadata", "name") != name || text(seen, "metadata", "annotations", releasedV1ArchiveOwner) != a.owner() ||
		value(seen, "immutable") != true || value(seen, "binaryData") != nil ||
		!reflect.DeepEqual(value(seen, "data"), value(desired, "data")) ||
		created != nil && benchmarkIdentity(seen) != benchmarkIdentity(created) {
		return errors.Join(err, writeErr, errHistoricalRootPublication)
	}
	return nil
}
