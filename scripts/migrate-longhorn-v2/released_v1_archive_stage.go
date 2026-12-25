package main

import (
	"context"
	"errors"
	"time"
)

func (c client) stageReleasedV1Archive(ctx context.Context, cm object, r releasedV1ArchiveRecord) error {
	if r.Phase != "destination-requested" {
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
	if err := verifyLonghornV2RetainClass(ctx, c); err != nil {
		return err
	}
	if err := verifyKeeperCopyHostname(ctx, c, a.node); err != nil {
		return err
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", a.scope(), releasedV1ArchiveDestination, true)
	if err != nil || claim != nil && !matchesReleasedV1ArchiveDestination(claim, a.destination()) {
		return errors.Join(err, errReleasedV1Archive)
	}
	var reservation *string
	if claim == nil || text(claim, "spec", "volumeName") == "" {
		reservation = &a.capacity
	}
	activation := temporaryV2Activation{c: c, source: r.AttemptSource, owner: r.AttemptRun, pools: c.inventoryPools}
	capacity, err := activation.observeRecoveryStorage(ctx, reservation)
	if err != nil {
		return err
	}
	if claim == nil {
		created, writeErr := c.create(ctx, r.AttemptSource, a.destination())
		claim, err = c.get(ctx, "persistentvolumeclaim", a.scope(), releasedV1ArchiveDestination, false)
		if err != nil || !matchesReleasedV1ArchiveDestination(claim, a.destination()) ||
			created != nil && benchmarkIdentity(claim) != benchmarkIdentity(created) {
			return errors.Join(err, writeErr, errReleasedV1Archive)
		}
	}
	probe, err := c.ensureReleasedV1ArchiveInitializer(ctx, r.AttemptSource, a)
	if err != nil {
		return err
	}
	next := r
	next.Phase, next.Destination, next.Initializer = "destination-verified", benchmarkIdentity(claim), benchmarkIdentity(probe)
	err = waitReadyWithin(ctx, 4*time.Minute, func(ctx context.Context) error {
		var proofErr error
		next.PV, next.Volume, proofErr = c.readReleasedV1ArchiveStaging(ctx, r, next.Destination, next.Initializer, capacity.Disks)
		return proofErr
	})
	if err != nil {
		return err
	}
	return c.advanceReleasedV1Archive(ctx, cm, next)
}

func (c client) ensureReleasedV1ArchiveInitializer(ctx context.Context, source string, a releasedV1ArchiveAssets) (object, error) {
	desired := a.initializePod()
	name := text(desired, "metadata", "name")
	probe, err := c.get(ctx, "pod", a.scope(), name, true)
	if err != nil {
		return nil, err
	}
	if probe != nil {
		expected, err := c.expectedCopyPodTopology(ctx, probe, desired, a.node)
		if err != nil || !recoveredNativeObject(probe, "v1", "Pod", a.scope()) ||
			!matchStorageCopyVolumePodShape(probe, expected, a.scope(), releasedV1ArchiveOwner) {
			return nil, errors.Join(err, errReleasedV1Archive)
		}
		phase := text(probe, "status", "phase")
		if phase != "Succeeded" && phase != "Failed" {
			return probe, nil
		}
		// A terminal initializer cannot supply a Ready attachment witness.
		// Retire that exact Pod before accepting a new initializer UID.
		identity := benchmarkIdentity(probe)
		if err := c.verifyReleasedArchivePods(ctx, a, identity); err != nil {
			return nil, err
		}
		if err := c.removeReleasedV1ArchivePod(ctx, a, source, identity); err != nil {
			return nil, err
		}
	}
	created, writeErr := c.create(ctx, source, desired)
	probe, err = c.get(ctx, "pod", a.scope(), name, false)
	if err != nil || created != nil && benchmarkIdentity(probe) != benchmarkIdentity(created) {
		return nil, errors.Join(err, writeErr, errReleasedV1Archive)
	}
	expected, err := c.expectedCopyPodTopology(ctx, probe, desired, a.node)
	if err != nil || !recoveredNativeObject(probe, "v1", "Pod", a.scope()) ||
		!matchStorageCopyVolumePodShape(probe, expected, a.scope(), releasedV1ArchiveOwner) {
		return nil, errors.Join(err, writeErr, errReleasedV1Archive)
	}
	return probe, nil
}

func (c client) verifyReleasedArchiveNamespace(ctx context.Context, a releasedV1ArchiveAssets, owner benchmarkResource) error {
	namespace, err := c.get(ctx, "namespace", "", a.scope(), false)
	if err != nil || !recoveredNativeObject(namespace, "v1", "Namespace", "") ||
		benchmarkIdentity(namespace) != owner ||
		text(namespace, "status", "phase") != "Active" ||
		text(namespace, "metadata", "annotations", releasedV1ArchiveOwner) != a.owner() ||
		text(namespace, "metadata", "labels", releasedV1ArchiveRunLabel) != a.run ||
		text(namespace, "metadata", "labels", "velero.io/exclude-from-backup") != "true" ||
		text(namespace, "metadata", "labels", "pod-security.kubernetes.io/enforce") != "restricted" {
		return errors.Join(err, errReleasedV1Archive)
	}
	return nil
}

func (c client) prepareReleasedV1ArchiveOriginal(ctx context.Context, cm object, r releasedV1ArchiveRecord) error {
	if r.Phase != "destination-verified" {
		return errReleasedV1Archive
	}
	if err := c.currentReleasedV1Archive(ctx, r); err != nil {
		return err
	}
	a, err := r.assets()
	if err != nil {
		return err
	}
	if err := c.removeReleasedV1ArchivePod(ctx, a, r.AttemptSource, r.Initializer); err != nil {
		return err
	}
	if err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		return c.verifyReleasedV1ArchiveDetached(ctx, r)
	}); err != nil {
		return err
	}
	if _, _, err := c.readReleasedV1ArchiveSource(ctx, r.SourceVolume.PVName, r.Confirmation); err != nil {
		return err
	}
	desired, err := r.SourceVolume.claim(a.scope(), a.owner())
	if err != nil {
		return err
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", a.scope(), releasedV1ArchiveClaim, true)
	if err != nil {
		return err
	}
	if claim == nil {
		created, writeErr := c.create(ctx, r.AttemptSource, desired)
		claim, err = c.get(ctx, "persistentvolumeclaim", a.scope(), releasedV1ArchiveClaim, false)
		if err != nil || created != nil && benchmarkIdentity(claim) != benchmarkIdentity(created) {
			return errors.Join(err, writeErr, errReleasedV1Archive)
		}
	}
	if !r.SourceVolume.matchesArchiveClaim(claim, a.scope(), a.owner()) || text(claim, "status", "phase") == "Bound" {
		return errReleasedV1Archive
	}
	next := r
	next.Phase, next.TemporaryClaim = "source-bind-requested", benchmarkIdentity(claim)
	return c.advanceReleasedV1Archive(ctx, cm, next)
}

func (c client) removeReleasedV1ArchivePod(ctx context.Context, a releasedV1ArchiveAssets, source string, id benchmarkResource) error {
	if !stageResourceMatches(id, id.Name, a.scope()) || !kubeName.MatchString(id.Name) {
		return errReleasedV1Archive
	}
	pod, err := c.get(ctx, "pod", a.scope(), id.Name, true)
	if err != nil || pod == nil {
		return err
	}
	if benchmarkIdentity(pod) != id || text(pod, "apiVersion") != "v1" || text(pod, "kind") != "Pod" ||
		text(pod, "metadata", "annotations", releasedV1ArchiveOwner) != a.owner() {
		return errReleasedV1Archive
	}
	return removeScratch(ctx, c, source, "pod", a.scope(), "/api/v1/namespaces/"+a.scope()+"/pods/"+id.Name, pod)
}
