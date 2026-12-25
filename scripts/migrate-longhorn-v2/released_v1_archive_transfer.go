package main

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"time"
)

const releasedArchiveWaiting = "RELEASED_V1_ARCHIVE_COPY=WAITING_FOR_ISOLATION"
const releasedArchiveVerified = releasedArchiveWaiting + "\nRELEASED_V1_ARCHIVE_COPY=VERIFIED"

func (c client) prepareReleasedV1ArchiveCopy(ctx context.Context, cm object, r releasedV1ArchiveRecord) error {
	if r.Phase != "copy-isolation-requested" {
		return errReleasedV1Archive
	}
	if err := c.currentReleasedV1Archive(ctx, r); err != nil {
		return err
	}
	a, err := r.assets()
	if err != nil {
		return err
	}
	if err := c.verifyReleasedArchiveNamespace(ctx, a, r.Namespace); err != nil {
		return err
	}
	next := r
	next.Phase = "copy-release-requested"
	policySpec := a.isolation().denyPolicy(a.run, a.source, releasedV1ArchiveOwner)
	for _, step := range []struct {
		resource, field string
		desired         object
		id              *benchmarkResource
	}{
		{"ciliumnetworkpolicies.cilium.io", "spec", policySpec, &next.Policy},
		{"configmap", "data", a.gate(), &next.Gate},
		{"pod", "", a.copyPod(), &next.CopyPod},
	} {
		asset, err := c.ensureReleasedV1ArchiveAsset(ctx, r.AttemptSource, a, step.resource, step.field, step.desired)
		if err != nil {
			return err
		}
		*step.id = benchmarkIdentity(asset)
	}
	return c.advanceReleasedV1Archive(ctx, cm, next)
}

func (c client) ensureReleasedV1ArchiveAsset(ctx context.Context, activeSource string, a releasedV1ArchiveAssets, resource, field string, desired object) (object, error) {
	name := text(desired, "metadata", "name")
	seen, err := c.get(ctx, resource, a.scope(), name, true)
	if err != nil {
		return nil, err
	}
	var writeErr error
	if seen == nil {
		_, writeErr = c.create(ctx, activeSource, desired)
		seen, err = c.get(ctx, resource, a.scope(), name, false)
	}
	if err != nil || !recoveredNativeObject(seen, text(desired, "apiVersion"), text(desired, "kind"), a.scope()) ||
		text(seen, "metadata", "name") != name || text(seen, "metadata", "annotations", releasedV1ArchiveOwner) != a.owner() ||
		field != "" && !reflect.DeepEqual(value(seen, field), value(desired, field)) {
		return nil, errors.Join(err, writeErr, errReleasedV1Archive)
	}
	return seen, nil
}

func (c client) releasedV1ArchiveCopyPreflight(ctx context.Context, r releasedV1ArchiveRecord) (releasedV1ArchiveAssets, object, object,
	[]cnpgRecoveryDiskBinding, error) {
	var zero releasedV1ArchiveAssets
	if err := c.currentReleasedV1Archive(ctx, r); err != nil {
		return zero, nil, nil, nil, err
	}
	a, err := r.assets()
	if err != nil {
		return zero, nil, nil, nil, err
	}
	activation := temporaryV2Activation{c: c, source: r.AttemptSource, owner: r.AttemptRun, pools: c.inventoryPools}
	capacity, err := activation.observeRecoveryStorage(ctx, nil)
	if err != nil {
		return zero, nil, nil, nil, err
	}
	gate, err := c.get(ctx, "configmap", a.scope(), r.Gate.Name, false)
	if err != nil || (!matchesArchiveCopyGate(gate, r, a, "hold") && !matchesArchiveCopyGate(gate, r, a, a.owner())) {
		return zero, nil, nil, nil, errors.Join(err, errReleasedV1Archive)
	}
	policy, err := c.get(ctx, "ciliumnetworkpolicies.cilium.io", a.scope(), r.Policy.Name, false)
	desired := a.isolation().denyPolicy(a.run, a.source, releasedV1ArchiveOwner)
	if err != nil || !recoveredNativeObject(policy, "cilium.io/v2", "CiliumNetworkPolicy", a.scope()) ||
		benchmarkIdentity(policy) != r.Policy || text(policy, "metadata", "annotations", releasedV1ArchiveOwner) != a.owner() ||
		!reflect.DeepEqual(value(policy, "spec"), value(desired, "spec")) {
		return zero, nil, nil, nil, errors.Join(err, errReleasedV1Archive)
	}
	return a, gate, policy, capacity.Disks, nil
}

func (c client) recordReleasedV1ArchiveIsolation(ctx context.Context, cm object, r releasedV1ArchiveRecord) error {
	if r.Phase != "copy-release-requested" {
		return errReleasedV1Archive
	}
	a, gate, policy, disks, err := c.releasedV1ArchiveCopyPreflight(ctx, r)
	if err != nil || !matchesArchiveCopyGate(gate, r, a, "hold") {
		return errors.Join(err, errReleasedV1Archive)
	}
	var before recoveryCiliumDatapath
	if err := waitReadyWithin(ctx, 4*time.Minute, func(ctx context.Context) error {
		var proofErr error
		before, proofErr = c.proveReleasedV1ArchiveCopyPod(ctx, a, r, policy, disks, releasedArchiveWaiting)
		return proofErr
	}); err != nil {
		return err
	}
	next := r
	next.Phase, next.CopyIsolation = "copy-isolation-verified", before
	return c.advanceReleasedV1Archive(ctx, cm, next)
}

func (c client) executeReleasedV1ArchiveCopy(ctx context.Context, cm object, r releasedV1ArchiveRecord) error {
	if r.Phase != "copy-isolation-verified" {
		return errReleasedV1Archive
	}
	a, gate, policy, disks, err := c.releasedV1ArchiveCopyPreflight(ctx, r)
	if err != nil {
		return err
	}
	if matchesArchiveCopyGate(gate, r, a, "hold") {
		fresh, err := c.proveReleasedV1ArchiveCopyPod(ctx, a, r, policy, disks, releasedArchiveWaiting)
		if err != nil || !sameStorageCopyIsolation(r.CopyIsolation, fresh) {
			return errors.Join(err, errReleasedV1Archive)
		}
		if err := c.currentReleasedV1Archive(ctx, r); err != nil {
			return err
		}
		writeErr := c.patch(ctx, "configmap", a.scope(), gate,
			object{"op": "test", "path": "/data/state", "value": "hold"},
			object{"op": "replace", "path": "/data/state", "value": a.owner()})
		seen, err := c.get(ctx, "configmap", a.scope(), r.Gate.Name, false)
		if err != nil || !matchesArchiveCopyGate(seen, r, a, a.owner()) {
			return errors.Join(err, writeErr, errReleasedV1Archive)
		}
	}
	if err := waitReadyWithin(ctx, 6*time.Minute, func(ctx context.Context) error {
		after, err := c.proveReleasedV1ArchiveCopyPod(ctx, a, r, policy, disks, releasedArchiveVerified)
		if err != nil {
			return err
		}
		if !sameStorageCopyIsolation(r.CopyIsolation, after) {
			return errors.Join(errReadinessTerminal, errReleasedV1Archive)
		}
		return nil
	}); err != nil {
		return err
	}
	next := r
	next.Phase = "archive-copied"
	return c.advanceReleasedV1Archive(ctx, cm, next)
}

func matchesArchiveCopyGate(gate object, r releasedV1ArchiveRecord, a releasedV1ArchiveAssets, expected string) bool {
	return recoveredNativeObject(gate, "v1", "ConfigMap", a.scope()) && benchmarkIdentity(gate) == r.Gate &&
		len(valueObject(gate, "data")) == 1 && text(gate, "data", "state") == expected &&
		text(gate, "metadata", "annotations", releasedV1ArchiveOwner) == a.owner()
}

func (c client) proveReleasedV1ArchiveCopyPod(ctx context.Context, a releasedV1ArchiveAssets, r releasedV1ArchiveRecord, policy object,
	disks []cnpgRecoveryDiskBinding, marker string) (recoveryCiliumDatapath, error) {
	var zero recoveryCiliumDatapath
	pod, err := c.readReleasedV1ArchivePod(ctx, a.copyPod(), r.CopyPod, a.node)
	if err != nil || text(pod, "status", "phase") != "Running" || !ready(valueObject(pod, "status")) {
		return zero, errors.Join(err, errReleasedV1Archive)
	}
	if err := c.verifyReleasedArchivePods(ctx, a, r.CopyPod); err != nil {
		return zero, err
	}
	logs, err := c.kubectl(ctx, nil, "logs", r.CopyPod.Name, "--namespace="+a.scope(), "--container=archive")
	if err != nil || strings.TrimSpace(string(logs)) != marker {
		return zero, errors.Join(err, errReleasedV1Archive)
	}
	if err := c.verifyReleasedV1ArchiveCopyStorage(ctx, a, r, disks); err != nil {
		return zero, err
	}
	return a.isolation().observe(ctx, c, pod, policy, a.run, a.node)
}

func (c client) verifyReleasedV1ArchiveCopyStorage(ctx context.Context, a releasedV1ArchiveAssets, r releasedV1ArchiveRecord, disks []cnpgRecoveryDiskBinding) error {
	original, err := c.get(ctx, "persistentvolumeclaim", a.scope(), releasedV1ArchiveClaim, false)
	if err != nil || benchmarkIdentity(original) != r.TemporaryClaim {
		return errors.Join(err, errReleasedV1Archive)
	}
	originalPV, err := c.get(ctx, "persistentvolume", "", r.SourceVolume.PVName, false)
	if err != nil || !r.SourceVolume.matchesBoundArchiveClaim(originalPV, original, a.scope(), a.owner(), r.TemporaryClaim.UID) {
		return errors.Join(err, errReleasedV1Archive)
	}
	volume, err := c.get(ctx, "volumes.longhorn.io", "longhorn-system", r.SourceVolume.PVName, false)
	if err != nil || !recoveredNativeObject(volume, "longhorn.io/v1beta2", "Volume", "longhorn-system") ||
		text(volume, "metadata", "uid") != r.SourceVolume.VolumeUID || text(volume, "spec", "dataEngine") != "v1" ||
		text(volume, "status", "state") != "attached" || text(volume, "status", "robustness") != "healthy" ||
		text(volume, "status", "currentNodeID") != a.node || text(volume, "spec", "nodeID") != a.node {
		return errors.Join(err, errReleasedV1Archive)
	}
	target, err := c.get(ctx, "persistentvolumeclaim", a.scope(), releasedV1ArchiveDestination, false)
	if err != nil || benchmarkIdentity(target) != r.Destination || !matchesReleasedV1ArchiveDestination(target, a.destination()) {
		return errors.Join(err, errReleasedV1Archive)
	}
	pv, v2, err := readQualifiedV2Attachment(ctx, c, target, a.node, a.scope(), a.capacity,
		strconv.FormatInt(r.SourceVolume.Bytes, 10), disks, errReleasedV1Archive)
	if err != nil || pv != r.PV || v2 != r.Volume {
		return errors.Join(err, errReleasedV1Archive)
	}
	return nil
}
