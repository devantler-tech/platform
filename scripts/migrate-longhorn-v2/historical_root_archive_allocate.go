package main

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"time"
)

const (
	historicalRootArchiveIntentName = "historical-v1-root-archive"
	historicalRootArchiveWorker     = "prod-worker-1"
	historicalRootArchiveSystem     = "longhorn-system"
)

// Keep one immutable allocation intent for this reviewed snapshot point.
// The run owns its namespace, but runs cannot each allocate an archive claim
// for the same point. An interrupted attempt keeps its intent and resources.
func historicalRootArchiveIntent(a releasedV1ArchiveAssets, proof historicalRootArchiveProof) object {
	return object{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": object{
			"namespace": historicalRootArchiveSystem, "name": historicalRootArchiveIntentName,
			"annotations": object{releasedV1ArchiveOwner: a.owner()},
		},
		"immutable": true,
		"data": object{
			"namespace": a.scope(), "worker": a.node, "capacity": a.capacity,
			"proof-run": proof.Run, "proof-source": proof.Source, "proof-job": proof.Job,
			"digest": proof.Digest, "binding": proof.Binding,
		},
	}
}

func matchHistoricalRootArchiveIntent(seen, desired object) bool {
	return recoveredNativeObject(seen, "v1", "ConfigMap", historicalRootArchiveSystem) &&
		text(seen, "metadata", "name") == historicalRootArchiveIntentName &&
		text(seen, "metadata", "annotations", releasedV1ArchiveOwner) == text(desired, "metadata", "annotations", releasedV1ArchiveOwner) &&
		value(seen, "immutable") == true && value(seen, "binaryData") == nil &&
		reflect.DeepEqual(value(seen, "data"), value(desired, "data"))
}

func historicalRootIntentAssets(intent object) (releasedV1ArchiveAssets, error) {
	run, source, _ := strings.Cut(text(intent, "metadata", "annotations", releasedV1ArchiveOwner), ":")
	return newReleasedV1ArchiveAssets(run, source, historicalRootArchiveWorker, historicalRootArchiveCapacity)
}

func readHistoricalRootStageAllocation(ctx context.Context, c client, run, source string, proof historicalRootArchiveProof,
) (releasedV1ArchiveAssets, object, error) {
	var zero releasedV1ArchiveAssets
	if c.context != "admin@prod" || !validBenchmarkOwner(run, source) || !proof.valid() || run == proof.Run {
		return zero, nil, errHistoricalRootStage
	}
	intent, err := c.get(ctx, "configmap", historicalRootArchiveSystem, historicalRootArchiveIntentName, true)
	if err != nil {
		return zero, nil, err
	}
	if intent == nil {
		a, err := newReleasedV1ArchiveAssets(run, source, historicalRootArchiveWorker, historicalRootArchiveCapacity)
		return a, nil, err
	}
	a, err := historicalRootIntentAssets(intent)
	if err != nil || a.run == run || a.run == proof.Run || !matchHistoricalRootArchiveIntent(intent, historicalRootArchiveIntent(a, proof)) {
		return zero, nil, errHistoricalRootStage
	}
	previous, err := readFinishedWorkflowRun(ctx, c, a.run, a.source, false,
		func(path string) bool { return path == historicalRootArchiveWorkflow })
	if err != nil || previous.Attempt != 1 || verifyHistoricalRootStageRevision(ctx, c, source, a.source) != nil {
		return zero, nil, errHistoricalRootStage
	}
	switch previous.Conclusion {
	case "failure", "cancelled", "timed_out":
		return a, intent, nil
	default:
		return zero, nil, errHistoricalRootStage
	}
}

func verifyHistoricalRootStageRevision(ctx context.Context, c client, current, previous string) error {
	return verifyHistoricalRootReviewedRevision(ctx, c, current, previous,
		historicalRootArchiveWorkflow, "scripts/migrate-longhorn-v2/historical_root_archive_operation.go",
		"scripts/migrate-longhorn-v2/historical_root_archive_allocate.go", "scripts/migrate-longhorn-v2/historical_root_archive_destination.go",
		"scripts/migrate-longhorn-v2/historical_root_archive_stream.go", "scripts/migrate-longhorn-v2/historical_root_archive_receiver.sh")
}

func (c client) allocateHistoricalRootArchive(ctx context.Context, a releasedV1ArchiveAssets,
	run, source string, proof historicalRootArchiveProof, intent object,
) (historicalRootDestination, error) {
	var zero historicalRootDestination
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return zero, err
	}
	if err := verifyLonghornV2RetainClass(ctx, c); err != nil {
		return zero, err
	}
	if err := verifyKeeperCopyHostname(ctx, c, a.node); err != nil {
		return zero, err
	}
	cm, err := c.get(ctx, "configmap", historicalRootArchiveSystem, historicalRootArchiveIntentName, true)
	desired := historicalRootArchiveIntent(a, proof)
	if err != nil || benchmarkIdentity(cm) != benchmarkIdentity(intent) ||
		cm != nil && !matchHistoricalRootArchiveIntent(cm, desired) {
		return zero, errors.Join(err, errHistoricalRootStage)
	}
	if cm == nil {
		namespace, err := c.get(ctx, "namespace", "", a.scope(), true)
		if err != nil || namespace != nil {
			return zero, errors.Join(err, errHistoricalRootStage)
		}
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", a.scope(), releasedV1ArchiveDestination, true)
	if err != nil || claim != nil && (cm == nil || !matchesReleasedV1ArchiveDestination(claim, a.destination())) {
		return zero, errors.Join(err, errHistoricalRootStage)
	}
	var reservation *string
	if claim == nil || text(claim, "spec", "volumeName") == "" {
		reservation = &a.capacity
	}
	activation := temporaryV2Activation{c: c, source: source, owner: run, pools: c.inventoryPools}
	capacity, err := activation.observeRecoveryStorage(ctx, reservation)
	if err != nil {
		return zero, err
	}
	if cm == nil {
		created, writeErr := c.create(ctx, source, desired)
		cm, err = c.get(ctx, "configmap", historicalRootArchiveSystem, historicalRootArchiveIntentName, false)
		if err != nil || !matchHistoricalRootArchiveIntent(cm, desired) ||
			created != nil && benchmarkIdentity(cm) != benchmarkIdentity(created) {
			return zero, errors.Join(err, writeErr, errHistoricalRootStage)
		}
	}
	destination := historicalRootDestination{Assets: a, Intent: benchmarkIdentity(cm), Disks: capacity.Disks}
	if err := c.ensureHistoricalRootArchiveAssets(ctx, source, &destination, claim); err != nil {
		return zero, err
	}
	if err := waitReadyWithin(ctx, 4*time.Minute, func(ctx context.Context) error {
		bound, err := c.get(ctx, "persistentvolumeclaim", a.scope(), releasedV1ArchiveDestination, false)
		if err != nil || benchmarkIdentity(bound) != destination.Claim || !matchesReleasedV1ArchiveDestination(bound, a.destination()) {
			return errHistoricalRootStage
		}
		destination.PV, destination.V2, err = readQualifiedV2Attachment(ctx, c, bound, a.node, a.scope(),
			historicalRootArchiveCapacity, strconv.FormatInt(historicalRootArchiveBytes, 10), destination.Disks, errHistoricalRootStage)
		if err != nil {
			return err
		}
		_, err = destination.observe(ctx, c, proof)
		return err
	}); err != nil {
		return zero, err
	}
	return destination, nil
}

func (c client) ensureHistoricalRootArchiveAssets(ctx context.Context, source string, d *historicalRootDestination, claim object) error {
	a := d.Assets
	namespace, err := c.get(ctx, "namespace", "", a.scope(), true)
	if err != nil {
		return err
	}
	if namespace == nil {
		created, writeErr := c.create(ctx, source, a.namespace())
		namespace, err = c.get(ctx, "namespace", "", a.scope(), false)
		if err != nil || created != nil && benchmarkIdentity(namespace) != benchmarkIdentity(created) {
			return errors.Join(err, writeErr, errHistoricalRootStage)
		}
	}
	d.Namespace = benchmarkIdentity(namespace)
	if err := waitReadyWithin(ctx, 30*time.Second, func(ctx context.Context) error {
		return c.verifyReleasedArchiveNamespace(ctx, a, d.Namespace)
	}); err != nil {
		return err
	}
	if claim == nil {
		created, writeErr := c.create(ctx, source, a.destination())
		claim, err = c.get(ctx, "persistentvolumeclaim", a.scope(), releasedV1ArchiveDestination, false)
		if err != nil || !matchesReleasedV1ArchiveDestination(claim, a.destination()) ||
			created != nil && benchmarkIdentity(claim) != benchmarkIdentity(created) {
			return errors.Join(err, writeErr, errHistoricalRootStage)
		}
	}
	d.Claim = benchmarkIdentity(claim)
	if err := c.removeTerminalHistoricalRootWriter(ctx, source, a); err != nil {
		return err
	}
	for _, step := range []struct {
		resource, field string
		desired         object
		identity        *benchmarkResource
	}{
		{"ciliumnetworkpolicies.cilium.io", "spec", a.isolation().denyPolicy(a.run, a.source, releasedV1ArchiveOwner), &d.Policy},
		{"configmap", "data", historicalRootReceiverConfig(a), &d.Script},
		{"pod", "", historicalRootReceiverPod(a), &d.Pod},
	} {
		asset, err := c.ensureReleasedV1ArchiveAsset(ctx, source, a, step.resource, step.field, step.desired)
		if err != nil {
			return err
		}
		*step.identity = benchmarkIdentity(asset)
	}
	return nil
}

func (c client) removeTerminalHistoricalRootWriter(ctx context.Context, source string, a releasedV1ArchiveAssets) error {
	pod, err := c.get(ctx, "pod", a.scope(), historicalRootArchivePod, true)
	if err != nil || pod == nil {
		return err
	}
	switch text(pod, "status", "phase") {
	case "Failed", "Succeeded":
		id := benchmarkIdentity(pod)
		expected, err := c.expectedCopyPodTopology(ctx, pod, historicalRootReceiverPod(a), a.node)
		if err != nil || !recoveredNativeObject(pod, "v1", "Pod", a.scope()) ||
			!matchStorageCopyVolumePodShape(pod, expected, a.scope(), releasedV1ArchiveOwner) ||
			c.verifyReleasedArchivePods(ctx, a, id) != nil {
			return errHistoricalRootStage
		}
		return c.removeReleasedV1ArchivePod(ctx, a, source, id)
	default:
		return nil
	}
}
