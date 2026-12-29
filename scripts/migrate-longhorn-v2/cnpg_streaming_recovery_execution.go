package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"regexp"
	"time"

	"github.com/devantler-tech/platform/internal/namespaceinventory"
)

const cnpgStreamCopyWaiting = "CNPG_STREAM_COPY=WAITING_FOR_ISOLATION"
const cnpgStreamCopyVerified = "CNPG_STREAM_COPY=VERIFIED format=plain manifest=SHA256 wal=VERIFIED"
const cnpgStreamReplayWaiting = "CNPG_STREAM_RESTORE=WAITING_FOR_ISOLATION"
const cnpgStreamReplayVerified = "CNPG_STREAM_RESTORE=VERIFIED manifest=VERIFIED wal=REPLAYED database=OPEN network=UNUSED"

const copyCNPGStreamingRecoveryOperation = "backup-v2-database-stream"

var cnpgStreamCopyConfirmation = regexp.MustCompile(`^backup-v2-database-stream:(substrate-db|kagent-db):([a-f0-9]{64}):(prod-worker-[123])$`)

func authorizeCNPGStreamingRecoveryCopy(getenv func(string) string) (string, string, error) {
	confirmation := getenv("LONGHORN_V2_CONFIRM")
	fields := cnpgStreamCopyConfirmation.FindStringSubmatch(confirmation)
	if len(fields) != 4 || fields[1] != getenv("LONGHORN_V2_DATABASE") || getenv("LONGHORN_V2_NODE") != "" ||
		getenv("LONGHORN_V2_OPERATION") != copyCNPGStreamingRecoveryOperation {
		return "", "", errCNPGStreamingRecoveryStage
	}
	return fields[2], fields[3], authorizeWorkflow(getenv, confirmation)
}

func copyCNPGStreamingRecovery(ctx context.Context, c client, database, run, source, dispatch, confirmation, node string) error {
	if c.context != "admin@prod" || !validBenchmarkOwner(run, source) || !benchmarkSourcePattern.MatchString(dispatch) || !retentionDigest.MatchString(confirmation) {
		return errCNPGStreamingRecoveryStage
	}
	binding, err := readCNPGStreamingRecoverySource(ctx, c, database, source)
	if err != nil {
		return err
	}
	current, err := cnpgStreamingRecoveryScope(binding)
	if err != nil || current != confirmation {
		return errCNPGStreamingRecoverySource
	}
	return runCNPGStreamingRecovery(ctx, c, binding, run, source, dispatch, node)
}

func runCNPGStreamingRecovery(ctx context.Context, c client, binding cnpgStreamSource, run, source, dispatch, node string) error {
	ctx, cancel := context.WithTimeout(ctx, 50*time.Minute)
	defer cancel()
	assets, err := renderCNPGStreamingRecoveryAssets(binding, run, source, node)
	if err != nil {
		return err
	}
	if err := verifyLonghornV2RetainClass(ctx, c); err != nil {
		return err
	}
	if err := verifyKeeperCopyHostname(ctx, c, node); err != nil {
		return err
	}
	if err := verifyCNPGStreamingRoom(ctx, c, node, assets.CopyPod, assets.ReplayPod); err != nil {
		return err
	}
	activation := temporaryV2Activation{c: c, source: source, owner: run, pools: c.inventoryPools}
	capacity, err := activation.observeRecoveryStorage(ctx, &binding.Capacity)
	if err != nil {
		return err
	}
	executor, err := corootKeeperFenceUser(ctx, c)
	if err != nil {
		return err
	}
	roster, err := observeBenchmarkAPIServers(ctx, c)
	if err != nil {
		return err
	}
	if err := verifyBenchmarkProviderEndpoints(ctx, os.Getenv("HCLOUD_TOKEN"), roster); err != nil {
		return fmt.Errorf("qualify the database streaming provider roster before preparing recovery: %w", err)
	}
	direct, _, err := namespaceinventory.LoadBenchmarkAdmissionClient(os.Getenv, roster[0].ExternalIP, "")
	if err != nil {
		return fmt.Errorf("qualify the database streaming admission client before preparing recovery: %w", err)
	}
	direct.CloseIdleConnections()
	record := cnpgStreamingRecoveryRecord{Version: 1, Run: run, Source: source, Node: node, Database: binding.Cluster.Name,
		Phase: "qualified", Cluster: binding.Cluster, Standby: binding.Member, SourcePV: binding.PV, SourceLH: binding.Volume, Barrier: binding.State}
	if dispatch != source {
		record.DispatchSource = dispatch
	}
	policy, err := cnpgStreamingRecoveryFence(record, assets, executor)
	if err != nil {
		return err
	}
	journal, err := newCNPGStreamingRecoveryJournal(ctx, c, record)
	if err != nil {
		return err
	}
	fence, err := journal.installStageFence(ctx, policy)
	if err != nil {
		return err
	}
	for _, asset := range []struct {
		key    string
		object object
	}{
		{key: "backup", object: assets.BackupClaim}, {key: "gate", object: assets.Gate}, {key: "copy-isolation", object: assets.CopyIsolation},
		{key: "copy-policy", object: assets.CopyPolicy}, {key: "source-policy", object: assets.SourcePolicy},
	} {
		if _, err := journal.create(ctx, asset.key, asset.object); err != nil {
			return err
		}
	}
	if err := journal.copyFromV2Standby(ctx, binding, assets, policy, fence, roster, capacity.Disks); err != nil {
		return err
	}
	capacity, err = activation.observeRecoveryStorage(ctx, &binding.Capacity)
	if err != nil {
		return err
	}
	if _, err := journal.create(ctx, "replay", assets.ReplayClaim); err != nil {
		return err
	}
	replayPolicy, err := journal.create(ctx, "replay-policy", assets.ReplayPolicy)
	if err != nil {
		return err
	}
	return journal.replayV2Backup(ctx, assets, replayPolicy, policy, fence, roster, capacity.Disks)
}

func (j *cnpgStreamingRecoveryJournal) installStageFence(ctx context.Context, policy object) (benchmarkFenceReceipt, error) {
	var none benchmarkFenceReceipt
	created, err := j.create(ctx, "admission-policy", policy)
	if err != nil {
		return none, err
	}
	binding := benchmarkDenyBinding(text(policy, "metadata", "name"), benchmarkIdentity(created).UID)
	valueObject(binding, "metadata")["annotations"] = object{cnpgStreamingRecoveryOwner: j.record.Run + ":" + j.record.Source}
	installed, err := j.create(ctx, "admission-binding", binding)
	if err != nil {
		return none, err
	}
	fence := benchmarkFenceReceipt{PolicyUID: benchmarkIdentity(created).UID, BindingUID: benchmarkIdentity(installed).UID}
	if !matchesOwnedBenchmarkFence(created, installed, policy, fence) {
		return none, errCNPGStreamingRecoveryStage
	}
	return fence, nil
}

func (j *cnpgStreamingRecoveryJournal) copyFromV2Standby(ctx context.Context, binding cnpgStreamSource, assets cnpgStreamingRecoveryAssets,
	policy object, fence benchmarkFenceReceipt, roster []benchmarkAPIServer, disks []cnpgRecoveryDiskBinding,
) error {
	epoch, err := proveCNPGStreamingRecoveryFence(ctx, j.c, j.record, assets, assets.CopyPod, policy, fence, roster)
	if err != nil {
		return fmt.Errorf("prove the database streaming copy admission fence: %w", err)
	}
	created, err := j.create(ctx, "copy-pod", assets.CopyPod)
	if err != nil || !matchesCNPGStreamingRecoveryPod(created, assets.CopyPod, j.record.Cluster.Namespace) {
		return errors.Join(err, errCNPGStreamingRecoveryStage)
	}
	var pv, volume benchmarkResource
	step, held := "", "no completed check"
	ready := func(ctx context.Context) error {
		step = "its Pod"
		pod, err := j.stagePod(ctx, created, "copy-pod")
		if err != nil {
			return err
		}
		step = "its storage"
		pv, volume, err = j.stageStorage(ctx, pod, "backup", disks)
		if err != nil {
			return err
		}
		step = "its first message"
		if err := j.stageLog(ctx, "copy-pod", cnpgStreamCopyWaiting); err != nil {
			return err
		}
		_, err = observeCNPGStreamingCopyNetwork(ctx, j.c, pod, binding, j.record.Run, &step)
		return err
	}
	err = waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		err := ready(ctx)
		if err != nil && ctx.Err() == nil {
			held = step // A check the deadline cut short says nothing about its subject.
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("the database copy was never released, held by %s: %w", held, err)
	}
	if err := j.recordV2Backing(ctx, "backup", pv, volume); err != nil {
		return err
	}
	current, err := readCNPGStreamingRecoverySource(ctx, j.c, j.record.Database, j.record.Source)
	if err != nil || !cnpgSameStreamSource(current, binding) {
		return errors.Join(err, errCNPGStreamingRecoverySource)
	}
	if err := j.verifyStageFence(ctx, policy, fence, epoch); err != nil {
		return err
	}
	pod, err := j.stagePod(ctx, created, "copy-pod")
	if err != nil {
		return err
	}
	if _, err := observeCNPGStreamingCopyNetwork(ctx, j.c, pod, binding, j.record.Run, &step); err != nil {
		return fmt.Errorf("the database copy was never released, held by %s: %w", step, err)
	}
	copyState := j.record.Run + ":" + j.record.Source
	if err := j.setStageGate(ctx, "hold", copyState, "copy-released"); err != nil {
		return err
	}
	if err := j.waitForStageCompletion(ctx, "copy-pod", cnpgStreamCopyWaiting, cnpgStreamCopyVerified, 12*time.Minute); err != nil {
		return err
	}
	// One failed read must not throw away a finished copy, nor a finished replay below.
	if err := waitReadyWithin(ctx, 2*time.Minute, func(ctx context.Context) error {
		current, err := readCNPGStreamingRecoverySource(ctx, j.c, j.record.Database, j.record.Source)
		if err != nil || !cnpgSameStreamSource(current, binding) {
			return errors.Join(err, errCNPGStreamingRecoverySource)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := j.setStageGate(ctx, copyState, "hold-replay", "copy-closed"); err != nil {
		return err
	}
	if err := j.completeStage(ctx, "copy-verified", "copy-pod"); err != nil {
		return err
	}
	if err := j.retireCopyPolicies(ctx); err != nil {
		return err
	}
	return j.waitForDetachedV2Stage(ctx, "backup")
}

func (j *cnpgStreamingRecoveryJournal) recordV2Backing(ctx context.Context, prefix string, pv, longhorn benchmarkResource) error {
	next := j.record
	next.Resources = maps.Clone(j.record.Resources)
	next.Resources[prefix+"-pv"], next.Resources[prefix+"-longhorn"] = pv, longhorn
	return j.replace(ctx, next)
}

func (j cnpgStreamingRecoveryJournal) verifyStageFence(ctx context.Context, policy object, receipt benchmarkFenceReceipt, expected benchmarkAdmissionEpoch) error {
	current, err := observeBenchmarkReferenceFence(ctx, j.c, policy, receipt)
	if err != nil || current != expected {
		return errors.Join(err, errCNPGStreamingRecoveryStage)
	}
	return nil
}

func (j cnpgStreamingRecoveryJournal) waitForStageCompletion(ctx context.Context, key, waiting, verified string, deadline time.Duration) error {
	return waitReadyWithin(ctx, deadline, func(ctx context.Context) error {
		recorded := j.record.Resources[key]
		pod, err := j.c.get(ctx, "pods", recorded.Namespace, recorded.Name, false)
		if err != nil || benchmarkIdentity(pod) != recorded {
			return errors.Join(err, errCNPGStreamingRecoveryStage)
		}
		switch text(pod, "status", "phase") {
		case "Succeeded":
			return j.stageLog(ctx, key, waiting, verified)
		case "Failed":
			return errors.Join(errReadinessTerminal, errCNPGStreamingRecoveryStage)
		default:
			return errCNPGStreamingRecoveryStage
		}
	})
}

func (j *cnpgStreamingRecoveryJournal) replayV2Backup(ctx context.Context, assets cnpgStreamingRecoveryAssets, isolationPolicy, policy object,
	fence benchmarkFenceReceipt, roster []benchmarkAPIServer, disks []cnpgRecoveryDiskBinding,
) error {
	epoch, err := proveCNPGStreamingRecoveryFence(ctx, j.c, j.record, assets, assets.ReplayPod, policy, fence, roster)
	if err != nil {
		return fmt.Errorf("prove the database streaming replay admission fence: %w", err)
	}
	created, err := j.create(ctx, "replay-pod", assets.ReplayPod)
	if err != nil || !matchesCNPGStreamingRecoveryPod(created, assets.ReplayPod, j.record.Cluster.Namespace) {
		return errors.Join(err, errCNPGStreamingRecoveryStage)
	}
	isolation := cnpgStreamingReplayIsolation(j.record.Cluster.Namespace)
	var pv, volume benchmarkResource
	err = waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		pod, err := j.stagePod(ctx, created, "replay-pod")
		if err != nil {
			return err
		}
		backupPV, backupVolume, err := j.stageStorage(ctx, pod, "backup", disks)
		if err != nil || backupPV != j.record.Resources["backup-pv"] || backupVolume != j.record.Resources["backup-longhorn"] {
			return errors.Join(err, errCNPGStreamingRecoveryStage)
		}
		pv, volume, err = j.stageStorage(ctx, pod, "replay", disks)
		if err != nil {
			return err
		}
		if err := j.stageLog(ctx, "replay-pod", cnpgStreamReplayWaiting); err != nil {
			return err
		}
		_, err = isolation.observe(ctx, j.c, pod, isolationPolicy, j.record.Run, j.record.Node)
		return err
	})
	if err != nil {
		return err
	}
	if err := j.recordV2Backing(ctx, "replay", pv, volume); err != nil {
		return err
	}
	if err := j.verifyStageFence(ctx, policy, fence, epoch); err != nil {
		return err
	}
	pod, err := j.stagePod(ctx, created, "replay-pod")
	if err != nil {
		return err
	}
	if _, err := isolation.observe(ctx, j.c, pod, isolationPolicy, j.record.Run, j.record.Node); err != nil {
		return err
	}
	replayState := j.record.Run + ":" + j.record.Source + ":replay"
	if err := j.setStageGate(ctx, "hold-replay", replayState, "replay-released"); err != nil {
		return err
	}
	if err := j.waitForStageCompletion(ctx, "replay-pod", cnpgStreamReplayWaiting, cnpgStreamReplayVerified, 10*time.Minute); err != nil {
		return err
	}
	if err := waitReadyWithin(ctx, 2*time.Minute, func(ctx context.Context) error {
		_, err := observeServingCNPGMigration(ctx, j.c, j.record.Database, j.record.Source)
		return err
	}); err != nil {
		return err
	}
	if err := j.setStageGate(ctx, replayState, "finished", "replay-closed"); err != nil {
		return err
	}
	if err := j.completeStage(ctx, "replay-verified", "replay-pod"); err != nil {
		return err
	}
	if err := j.retireStageAsset(ctx, "replay-policy", "ciliumnetworkpolicies.cilium.io", "/apis/cilium.io/v2", "ciliumnetworkpolicies"); err != nil {
		return err
	}
	if err := j.retireStageAsset(ctx, "gate", "configmap", "/api/v1", "configmaps"); err != nil {
		return err
	}
	for _, key := range []string{"backup", "replay"} {
		if err := j.waitForDetachedV2Stage(ctx, key); err != nil {
			return err
		}
	}
	if err := j.verifyStageFence(ctx, policy, fence, epoch); err != nil {
		return err
	}
	next := j.record
	next.Phase = "verified-retained"
	return j.replace(ctx, next)
}

func (j *cnpgStreamingRecoveryJournal) completeStage(ctx context.Context, phase, pod string) error {
	next := j.record
	next.Phase = phase
	if err := j.replace(ctx, next); err != nil {
		return err
	}
	return j.retireStageAsset(ctx, pod, "pod", "/api/v1", "pods")
}

func (j cnpgStreamingRecoveryJournal) retireCopyPolicies(ctx context.Context) error {
	for _, key := range []string{"source-policy", "copy-policy"} {
		if err := j.retireStageAsset(ctx, key, "ciliumnetworkpolicies.cilium.io", "/apis/cilium.io/v2", "ciliumnetworkpolicies"); err != nil {
			return err
		}
	}
	return j.retireStageAsset(ctx, "copy-isolation", "networkpolicy", "/apis/networking.k8s.io/v1", "networkpolicies")
}

// The Pod fence lets only the executor change these Pods. A foreground deletion ends
// with an update by the garbage collector, which the fence denies, so the Pod would stay.
const cnpgStreamingPodPropagation = "Background"

func (j cnpgStreamingRecoveryJournal) retireStageAsset(ctx context.Context, key, kind, api, resource string) error {
	if _, err := j.current(ctx); err != nil {
		return err
	}
	id := j.record.Resources[key]
	if !stageResourceMatches(id, id.Name, j.record.Cluster.Namespace) {
		return errCNPGStreamingRecoveryStage
	}
	actual, err := j.c.get(ctx, kind, id.Namespace, id.Name, false)
	if err != nil || benchmarkIdentity(actual) != id ||
		text(actual, "metadata", "annotations", cnpgStreamingRecoveryOwner) != j.record.Run+":"+j.record.Source ||
		(kind == "pod" && text(actual, "status", "phase") != "Succeeded") {
		return errors.Join(err, errCNPGStreamingRecoveryStage)
	}
	propagation := "Foreground"
	if kind == "pod" {
		propagation = cnpgStreamingPodPropagation
	}
	return removeScratchWithPropagation(ctx, j.c, j.record.Source, kind, id.Namespace,
		api+"/namespaces/"+id.Namespace+"/"+resource+"/"+id.Name, actual, propagation)
}
