package main

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"time"

	"github.com/devantler-tech/platform/internal/longhorninventory"
	"github.com/devantler-tech/platform/internal/namespaceinventory"
)

const restoreHistoricalRootOperation = namespaceinventory.HistoricalRootRestoreOperation

func runHistoricalRootRestore(ctx context.Context, c client, run, source string, input historicalRootArchiveInput) error {
	if c.context != "admin@prod" || !validBenchmarkOwner(run, source) || run == input.Run || !validFleetDMAppliedDigest(input.Artifact) {
		return errHistoricalRootRestore
	}
	ctx, cancel := context.WithTimeout(ctx, 52*time.Minute)
	defer cancel()
	archive, err := readHistoricalRootOffsiteArchive(ctx, c, source, input.Run, input.Source)
	if err != nil {
		return err
	}
	if err := c.verifyStorageMigrationRelease(ctx, input.Artifact); err != nil {
		return err
	}
	if err := archive.Destination.detached(ctx, c); err != nil {
		return err
	}
	velero, err := captureNativeRestoreVelero(ctx, c, source)
	if err != nil {
		return err
	}
	plan, err := historicalRootRestoreAssets(run, source, archive, "docker.io/velero/velero@sha256:"+velero.Digest)
	if err != nil {
		return err
	}
	if err := verifyLonghornV2RetainClass(ctx, c); err != nil {
		return err
	}
	if err := verifyKeeperCopyHostname(ctx, c, historicalRootRestoreWorker); err != nil {
		return err
	}
	activation := temporaryV2Activation{c: c, source: source, owner: run, pools: c.inventoryPools}
	capacity, err := activation.recoveryClaimStorage(ctx, historicalRootArchiveCapacity)
	if err != nil {
		return err
	}
	executor, err := corootKeeperFenceUser(ctx, c)
	if err != nil {
		return err
	}
	policy, err := historicalRootRestoreFence(plan, archive, run, source, executor)
	if err != nil {
		return err
	}
	intent, err := reserveHistoricalRootRestore(ctx, c, archive, plan.Isolation.Namespace, run, source)
	if err != nil {
		return err
	}
	proof, err := c.installHistoricalRootRestore(ctx, plan, archive, policy, run, source)
	if err != nil {
		return err
	}
	// Check the source, runtime and installed controls immediately before
	// allowing Velero to create a Pod from the archived object.
	if err := archive.rebind(ctx, c); err != nil {
		return err
	}
	currentVelero, err := captureNativeRestoreVelero(ctx, c, source)
	if err != nil || currentVelero != velero || c.verifyStorageMigrationRelease(ctx, input.Artifact) != nil {
		return errHistoricalRootRestore
	}
	if err := c.verifyHistoricalRootRestoreControls(ctx, plan, proof); err != nil {
		return err
	}
	if _, err := observeBenchmarkReferenceFence(ctx, c, policy, proof.Fence); err != nil {
		return err
	}
	restore, err := c.create(ctx, source, plan.Assets.restore)
	restoreID := benchmarkIdentity(restore)
	if err != nil || !historicalRootRestoreMatches(restore, plan.Assets.restore, restoreID) {
		return errHistoricalRootRestore
	}
	var result historicalRootRestoreResult
	if err := waitReadyWithin(ctx, 30*time.Minute, func(ctx context.Context) error {
		var err error
		result, err = c.verifyHistoricalRootRestoreResult(ctx, plan, archive, proof, restoreID, capacity.Disks, run, source)
		return err
	}); err != nil {
		return err
	}
	readiness := func() error {
		currentVelero, err := captureNativeRestoreVelero(ctx, c, source)
		if err != nil || currentVelero != velero || c.verifyStorageMigrationRelease(ctx, input.Artifact) != nil {
			return errHistoricalRootRestore
		}
		if err := archive.rebind(ctx, c); err != nil {
			return err
		}
		if _, err := observeBenchmarkReferenceFence(ctx, c, policy, proof.Fence); err != nil {
			return err
		}
		return c.verifyHistoricalRootRestoreControls(ctx, plan, proof)
	}
	if err := readiness(); err != nil {
		return err
	}
	pod, err := c.get(ctx, "pod", result.Pod.Namespace, result.Pod.Name, false)
	if err != nil || benchmarkIdentity(pod) != result.Pod || text(pod, "metadata", "annotations", releasedV1ArchiveOwner) != run+":"+source {
		return errHistoricalRootRestore
	}
	if err := removeScratch(ctx, c, source, "pod", result.Pod.Namespace,
		"/api/v1/namespaces/"+result.Pod.Namespace+"/pods/"+result.Pod.Name, pod); err != nil {
		return err
	}
	if err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		return c.verifyDetachedV2ArchiveBackend(ctx, result.PV, result.Volume, historicalRootArchiveBytes)
	}); err != nil {
		return err
	}
	if err := readiness(); err != nil {
		return err
	}
	verification, err := recordHistoricalRootRestore(ctx, c, archive, run, source, intent, restoreID, proof, result)
	if err != nil {
		return err
	}
	if err := retireHistoricalRootRestore(ctx, c, source, run, archive, plan, policy, proof, result, restoreID, verification); err != nil {
		return err
	}
	fmt.Printf("HISTORICAL_ROOT_ARCHIVE=RESTORED engine=v2 source=KOPIA scratch=RETIRED run=%s binding_sha256=%s\n", run, archive.Proof.Binding)
	return nil
}

func reserveHistoricalRootRestore(ctx context.Context, c client, archive historicalRootOffsiteArchive, namespace, run, source string) (benchmarkResource, error) {
	var zero benchmarkResource
	a := archive.Destination.Assets
	const name = "historical-root-restore-intent"
	before, err := c.get(ctx, "configmap", a.scope(), name, true)
	if err != nil || before != nil {
		return zero, errHistoricalRootRestore
	}
	desired := object{"apiVersion": "v1", "kind": "ConfigMap", "metadata": a.metadata(name), "immutable": true,
		"data": object{"binding": archive.Proof.Binding, "backup-receipt-uid": archive.Record.UID,
			"workflow-run": run, "source": source, "restore-namespace": namespace}}
	created, err := c.create(ctx, source, desired)
	if err != nil {
		return zero, errHistoricalRootRestore
	}
	seen, err := c.get(ctx, "configmap", a.scope(), name, false)
	if err != nil || benchmarkIdentity(seen) != benchmarkIdentity(created) || !historicalRootReopenedMatches(seen, desired) {
		return zero, errHistoricalRootRestore
	}
	return benchmarkIdentity(seen), nil
}

type historicalRootRestoreControls struct {
	Fence                           benchmarkFenceReceipt
	Namespace, Network, Claim, Mods benchmarkResource
}

func (c client) installHistoricalRootRestore(ctx context.Context, plan historicalRootRestorePlan, archive historicalRootOffsiteArchive,
	policy object, run, source string,
) (historicalRootRestoreControls, error) {
	var installed historicalRootRestoreControls
	namespace := plan.Isolation.Namespace
	for _, kind := range []struct{ resource, ns, name string }{
		{"validatingadmissionpolicies", "", namespace}, {"validatingadmissionpolicybindings", "", namespace},
		{"namespace", "", namespace}, {"restores.velero.io", "velero", namespace},
	} {
		existing, err := c.get(ctx, kind.resource, kind.ns, kind.name, true)
		if err != nil || existing != nil {
			return installed, errHistoricalRootRestore
		}
	}
	created, err := c.create(ctx, source, policy)
	if err != nil || !matchesOwnedBenchmarkPolicy(created, policy, benchmarkIdentity(created).UID) {
		return installed, errHistoricalRootRestore
	}
	installed.Fence.PolicyUID = benchmarkIdentity(created).UID
	binding, err := c.create(ctx, source, benchmarkDenyBinding(namespace, installed.Fence.PolicyUID))
	installed.Fence.BindingUID = benchmarkIdentity(binding).UID
	if err != nil || !matchesOwnedBenchmarkFence(created, binding, policy, installed.Fence) {
		return installed, errHistoricalRootRestore
	}
	for _, step := range []struct {
		resource string
		desired  object
		identity *benchmarkResource
	}{
		{"namespace", plan.Assets.namespace, &installed.Namespace}, {"ciliumnetworkpolicies.cilium.io", plan.Assets.network, &installed.Network},
		{"persistentvolumeclaim", plan.Assets.claim, &installed.Claim}, {"configmap", plan.Assets.modifiers, &installed.Mods},
	} {
		created, err := c.create(ctx, source, step.desired)
		if err != nil {
			return installed, err
		}
		*step.identity = benchmarkIdentity(created)
	}
	if err := proveHistoricalRootRestoreFence(ctx, c, plan, archive, run, source, policy, installed.Fence); err != nil {
		return installed, err
	}
	return installed, nil
}

func (c client) verifyHistoricalRootRestoreControls(ctx context.Context, plan historicalRootRestorePlan, proof historicalRootRestoreControls) error {
	for _, step := range []struct {
		resource string
		desired  object
		id       benchmarkResource
	}{
		{"namespace", plan.Assets.namespace, proof.Namespace},
		{"ciliumnetworkpolicies.cilium.io", plan.Assets.network, proof.Network},
		{"configmap", plan.Assets.modifiers, proof.Mods},
	} {
		current, err := c.get(ctx, step.resource, step.id.Namespace, step.id.Name, false)
		if err != nil || !openBaoAuditReplayAssetMatches(current, step.desired, step.id) ||
			text(current, "metadata", "annotations", releasedV1ArchiveOwner) != text(step.desired, "metadata", "annotations", releasedV1ArchiveOwner) {
			return errHistoricalRootRestore
		}
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", proof.Claim.Namespace, proof.Claim.Name, false)
	if err != nil || !historicalRootRestoreClaimMatches(claim, plan.Assets.claim, proof.Claim) {
		return errHistoricalRootRestore
	}
	return nil
}

func historicalRootRestoreClaimMatches(current, desired object, identity benchmarkResource) bool {
	if !recoveredNativeObject(current, "v1", "PersistentVolumeClaim", identity.Namespace) ||
		benchmarkIdentity(current) != identity || text(current, "metadata", "name") != historicalRootReplayClaim ||
		text(current, "metadata", "labels", historicalRootReplayOwner) != text(desired, "metadata", "labels", historicalRootReplayOwner) ||
		text(current, "metadata", "labels", "velero.io/exclude-from-backup") != "true" || value(current, "metadata", "ownerReferences") != nil {
		return false
	}
	got, want := valueObject(current, "spec"), valueObject(desired, "spec")
	for key, value := range want {
		if !reflect.DeepEqual(got[key], value) {
			return false
		}
	}
	for key := range got {
		if key != "volumeName" && want[key] == nil {
			return false
		}
	}
	return true
}

type historicalRootRestoreResult struct{ Pod, PV, Volume, Transfer benchmarkResource }

func (c client) verifyHistoricalRootRestoreResult(ctx context.Context, plan historicalRootRestorePlan, archive historicalRootOffsiteArchive,
	proof historicalRootRestoreControls, restoreID benchmarkResource, disks []cnpgRecoveryDiskBinding, run, source string,
) (historicalRootRestoreResult, error) {
	var zero historicalRootRestoreResult
	parent, err := c.get(ctx, "restores.velero.io", "velero", restoreID.Name, false)
	if err != nil || !historicalRootRestoreMatches(parent, plan.Assets.restore, restoreID) {
		return zero, errors.Join(errReadinessTerminal, errHistoricalRootRestore)
	}
	if oldOpenBaoAuditRestoreFinished(text(parent, "status", "phase")) && cleanVeleroResult(parent) != nil {
		return zero, errors.Join(errReadinessTerminal, errHistoricalRootRestore)
	}
	if err := cleanVeleroResult(parent); err != nil {
		return zero, err
	}
	namespace := plan.Isolation.Namespace
	pod, err := c.get(ctx, "pod", namespace, archive.BackupPod.Name, false)
	podID := benchmarkIdentity(pod)
	if err != nil || !stageResourceMatches(podID, archive.BackupPod.Name, namespace) || podID.UID == archive.BackupPod.UID ||
		text(pod, "status", "phase") != "Running" || !ready(valueObject(pod, "status")) {
		return zero, errHistoricalRootRestore
	}
	expected := historicalRootRestorePod(plan, archive, run, source, restoreID.UID)
	done, err := c.readReleasedV1ArchivePod(ctx, expected, podID, historicalRootRestoreWorker)
	if err != nil || text(done, "status", "phase") != "Running" || !ready(valueObject(done, "status")) {
		return zero, errHistoricalRootRestore
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", namespace, historicalRootReplayClaim, false)
	if err != nil || !historicalRootRestoreClaimMatches(claim, plan.Assets.claim, proof.Claim) || proof.Claim.UID == archive.Destination.Claim.UID {
		return zero, errHistoricalRootRestore
	}
	pv, volume, err := readQualifiedV2Attachment(ctx, c, claim, historicalRootRestoreWorker, namespace, historicalRootArchiveCapacity,
		strconv.FormatInt(historicalRootArchiveBytes, 10), disks, errHistoricalRootRestore)
	if err != nil || pv.UID == archive.Destination.PV.UID || volume.UID == archive.Destination.V2.UID {
		return zero, errHistoricalRootRestore
	}
	policy, err := c.get(ctx, "ciliumnetworkpolicies.cilium.io", namespace, proof.Network.Name, false)
	if err != nil || !openBaoAuditReplayAssetMatches(policy, plan.Assets.network, proof.Network) ||
		text(policy, "metadata", "annotations", releasedV1ArchiveOwner) != run+":"+source {
		return zero, errHistoricalRootRestore
	}
	if _, err := plan.Isolation.observe(ctx, c, done, policy, run, historicalRootRestoreWorker); err != nil {
		return zero, err
	}
	transfers, err := c.list(ctx, "podvolumerestores.velero.io", "velero")
	if err != nil || !recoveredStorageInventory(transfers, "velero.io/v1", "PodVolumeRestore", "velero") {
		return zero, errHistoricalRootRestore
	}
	transfer, err := bindHistoricalRootRestoreTransfer(parent, podID, proof.Claim, archive, transfers)
	if err != nil {
		return zero, err
	}
	log, err := c.kubectl(ctx, nil, "logs", podID.Name, "--namespace="+namespace, "--container=archive")
	expectedLog := fmt.Sprintf("HISTORICAL_ROOT_STREAM=REOPENED bytes=%d binding_sha256=%s image_sha256=%s\n",
		longhorninventory.HistoricalRootBytes, archive.Proof.Binding, archive.Proof.Digest)
	if err != nil || string(log) != expectedLog {
		return zero, errHistoricalRootRestore
	}
	current, err := c.readReleasedV1ArchivePod(ctx, expected, podID, historicalRootRestoreWorker)
	if err != nil || !reflect.DeepEqual(value(done, "status", "containerStatuses"), value(current, "status", "containerStatuses")) {
		return zero, errHistoricalRootRestore
	}
	return historicalRootRestoreResult{Pod: podID, PV: pv, Volume: volume, Transfer: transfer}, nil
}

func bindHistoricalRootRestoreTransfer(restore object, pod, claim benchmarkResource, archive historicalRootOffsiteArchive,
	transfers []object,
) (benchmarkResource, error) {
	source := filesystemRestorePayload{Namespace: archive.BackupPod.Namespace, Volume: "data", Location: archive.Backup.Location.Name,
		Snapshot: archive.Backup.Snapshot, Bytes: archive.Backup.Bytes, MaxBytes: historicalRootArchiveBytes}
	parent := benchmarkIdentity(restore)
	var matched benchmarkResource
	for _, entry := range transfers {
		if !controlledBy(entry, restore) && text(entry, "metadata", "labels", "velero.io/restore-name") != parent.Name &&
			text(entry, "metadata", "labels", "velero.io/restore-uid") != parent.UID &&
			text(entry, "spec", "pod", "uid") != pod.UID && text(entry, "metadata", "labels", "velero.io/pvc-uid") != claim.UID {
			continue
		}
		if matched != (benchmarkResource{}) || !filesystemRestoredPayload(entry, restore, pod, claim, source) {
			return benchmarkResource{}, errHistoricalRootRestore
		}
		matched = benchmarkIdentity(entry)
	}
	if matched == (benchmarkResource{}) {
		return matched, errHistoricalRootRestore
	}
	return matched, nil
}

func recordHistoricalRootRestore(ctx context.Context, c client, archive historicalRootOffsiteArchive, run, source string,
	intent, restore benchmarkResource, controls historicalRootRestoreControls, result historicalRootRestoreResult,
) (benchmarkResource, error) {
	a := archive.Destination.Assets
	seenIntent, err := c.get(ctx, "configmap", a.scope(), intent.Name, false)
	if err != nil || benchmarkIdentity(seenIntent) != intent || value(seenIntent, "immutable") != true {
		return benchmarkResource{}, errHistoricalRootRestore
	}
	name := "historical-root-restored-" + run
	desired := object{"apiVersion": "v1", "kind": "ConfigMap", "metadata": a.metadata(name), "immutable": true,
		"data": object{"binding": archive.Proof.Binding, "digest": archive.Proof.Digest,
			"backup-receipt-uid": archive.Record.UID, "workflow-run": run, "source": source,
			"restore-uid": restore.UID, "transfer-uid": result.Transfer.UID, "pod-uid": result.Pod.UID,
			"namespace-uid": controls.Namespace.UID, "claim-uid": controls.Claim.UID, "pv-name": result.PV.Name, "pv-uid": result.PV.UID,
			"volume-name": result.Volume.Name, "volume-uid": result.Volume.UID,
			"fence-uid": controls.Fence.PolicyUID, "fence-binding-uid": controls.Fence.BindingUID,
			"network-uid": controls.Network.UID, "modifier-uid": controls.Mods.UID}}
	created, writeErr := c.create(ctx, source, desired)
	seen, err := c.get(ctx, "configmap", a.scope(), name, false)
	if err != nil || !historicalRootReopenedMatches(seen, desired) ||
		created != nil && benchmarkIdentity(seen) != benchmarkIdentity(created) {
		return benchmarkResource{}, errors.Join(err, writeErr, errHistoricalRootRestore)
	}
	return benchmarkIdentity(seen), nil
}
