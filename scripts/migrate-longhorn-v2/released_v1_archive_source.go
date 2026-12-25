package main

import (
	"context"
	"errors"
	"reflect"
	"time"
)

func (c client) currentReleasedV1Archive(ctx context.Context, r releasedV1ArchiveRecord) error {
	if c.context != "admin@prod" || !r.valid() {
		return errReleasedV1Archive
	}
	if err := sourceCurrent(ctx, c.run, r.AttemptSource); err != nil {
		return err
	}
	cm, err := c.get(ctx, "configmap", "longhorn-system", r.journalName(), false)
	if err != nil {
		return err
	}
	actual, err := readReleasedV1ArchiveRecord(cm)
	if err != nil || !reflect.DeepEqual(actual, r) {
		return errors.Join(err, errReleasedV1Archive)
	}
	if r.Namespace != (benchmarkResource{}) {
		a, err := r.assets()
		if err != nil {
			return err
		}
		return c.verifyReleasedArchiveNamespace(ctx, a, r.Namespace)
	}
	return nil
}

func (c client) bindReleasedV1ArchiveSource(ctx context.Context, r releasedV1ArchiveRecord) error {
	if r.Phase != "source-bind-requested" {
		return errReleasedV1Archive
	}
	if err := c.currentReleasedV1Archive(ctx, r); err != nil {
		return err
	}
	a, err := r.assets()
	if err != nil {
		return err
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", a.scope(), releasedV1ArchiveClaim, false)
	if err != nil || benchmarkIdentity(claim) != r.TemporaryClaim {
		return errors.Join(err, errReleasedV1Archive)
	}
	pv, err := c.get(ctx, "persistentvolume", "", r.SourceVolume.PVName, false)
	if err != nil {
		return err
	}
	source := r.SourceVolume
	if source.matchesBoundArchiveClaim(pv, claim, a.scope(), a.owner(), r.TemporaryClaim.UID) {
		return c.verifyReleasedArchiveBackendIdle(ctx, source)
	}
	qualified, pv, err := c.readReleasedV1ArchiveSource(ctx, source.PVName, r.Confirmation)
	if err != nil || !reflect.DeepEqual(qualified, source) {
		return errors.Join(err, errReleasedV1Archive)
	}
	changes, err := source.bindChanges(pv, claim, a.scope(), a.owner())
	if err != nil {
		return err
	}
	if err := c.currentReleasedV1Archive(ctx, r); err != nil {
		return err
	}
	writeErr := c.patch(ctx, "persistentvolume", "", pv, changes...)
	proofErr := waitReadyWithin(ctx, 90*time.Second, func(ctx context.Context) error {
		currentPV, err := c.get(ctx, "persistentvolume", "", source.PVName, false)
		if err != nil {
			return err
		}
		currentClaim, err := c.get(ctx, "persistentvolumeclaim", a.scope(), releasedV1ArchiveClaim, false)
		if err != nil {
			return err
		}
		if benchmarkIdentity(currentClaim) != r.TemporaryClaim || text(currentPV, "metadata", "uid") != source.PVUID {
			return errors.Join(errReadinessTerminal, errReleasedV1Archive)
		}
		if !source.matchesBoundArchiveClaim(currentPV, currentClaim, a.scope(), a.owner(), r.TemporaryClaim.UID) {
			return errReleasedV1Archive
		}
		return c.verifyReleasedArchiveBackendIdle(ctx, source)
	})
	if proofErr != nil {
		return errors.Join(writeErr, proofErr)
	}
	return nil
}

func (c client) verifyReleasedArchiveBackendIdle(ctx context.Context, source releasedV1Archive) error {
	backend, err := c.readReleasedArchiveBackend(ctx, source.PVName)
	if err != nil || !source.idleSource(backend.volume, backend.tickets, backend.attachments) {
		return errors.Join(err, errReleasedV1Archive)
	}
	return nil
}

func (c client) readReleasedArchiveBackend(ctx context.Context, pvName string) (detachedV1SourceObjects, error) {
	volume, err := c.get(ctx, "volumes.longhorn.io", "longhorn-system", pvName, false)
	if err != nil {
		return detachedV1SourceObjects{}, err
	}
	tickets, err := c.get(ctx, "volumeattachments.longhorn.io", "longhorn-system", pvName, false)
	if err != nil {
		return detachedV1SourceObjects{}, err
	}
	attachments, err := c.list(ctx, "volumeattachments.storage.k8s.io", "")
	if err != nil {
		return detachedV1SourceObjects{}, err
	}
	return detachedV1SourceObjects{volume: volume, tickets: tickets, attachments: attachments}, nil
}

func (c client) restoreReleasedV1ArchiveSource(ctx context.Context, r releasedV1ArchiveRecord) error {
	if r.Phase != "archive-copied" {
		return errReleasedV1Archive
	}
	if err := c.currentReleasedV1Archive(ctx, r); err != nil {
		return err
	}
	a, err := r.assets()
	if err != nil {
		return err
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", a.scope(), releasedV1ArchiveClaim, true)
	if err != nil || claim != nil {
		return errors.Join(err, errReleasedV1Archive)
	}
	source := r.SourceVolume
	original, _, err := c.readReleasedV1ArchiveSource(ctx, source.PVName, r.Confirmation)
	if err == nil && reflect.DeepEqual(original, source) {
		return nil
	}
	pv, err := c.get(ctx, "persistentvolume", "", source.PVName, false)
	if err != nil {
		return err
	}
	backend, err := c.readReleasedArchiveBackend(ctx, source.PVName)
	if err != nil {
		return err
	}
	changes, err := source.restoreChanges(pv, claim, backend.volume, backend.tickets, backend.attachments,
		a.scope(), a.owner(), r.TemporaryClaim.UID)
	if err != nil {
		return err
	}
	if err := c.currentReleasedV1Archive(ctx, r); err != nil {
		return err
	}
	writeErr := c.patch(ctx, "persistentvolume", "", pv, changes...)
	proofErr := waitReadyWithin(ctx, 90*time.Second, func(ctx context.Context) error {
		qualified, _, err := c.readReleasedV1ArchiveSource(ctx, source.PVName, r.Confirmation)
		if err != nil || !reflect.DeepEqual(qualified, source) {
			return errors.Join(err, errReleasedV1Archive)
		}
		return nil
	})
	if proofErr != nil {
		return errors.Join(writeErr, proofErr)
	}
	return nil
}
