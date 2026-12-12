package main

import (
	"context"
	"errors"
	"time"
)

func (c client) finishReleasedV1ArchiveSource(ctx context.Context, cm object, r releasedV1ArchiveRecord) error {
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
	if err := c.removeReleasedV1ArchivePod(ctx, a, r.AttemptSource, r.CopyPod); err != nil {
		return err
	}
	if err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		if err := c.verifyReleasedArchiveBackendIdle(ctx, r.SourceVolume); err != nil {
			return err
		}
		return c.verifyReleasedV1ArchiveDetached(ctx, r)
	}); err != nil {
		return err
	}
	temporary, err := c.get(ctx, "persistentvolumeclaim", a.scope(), releasedV1ArchiveClaim, true)
	if err != nil {
		return err
	}
	if temporary != nil {
		pv, err := c.get(ctx, "persistentvolume", "", r.SourceVolume.PVName, false)
		if err != nil || benchmarkIdentity(temporary) != r.TemporaryClaim ||
			!r.SourceVolume.matchesBoundArchiveClaim(pv, temporary, a.scope(), a.owner(), r.TemporaryClaim.UID) {
			return errors.Join(err, errReleasedV1Archive)
		}
		path := "/api/v1/namespaces/" + a.scope() + "/persistentvolumeclaims/" + releasedV1ArchiveClaim
		if err := removeScratch(ctx, c, r.AttemptSource, "persistentvolumeclaim", a.scope(), path, temporary); err != nil {
			return err
		}
	}
	if err := waitReadyWithin(ctx, 90*time.Second, func(ctx context.Context) error {
		pv, err := c.get(ctx, "persistentvolume", "", r.SourceVolume.PVName, false)
		if err != nil || !r.SourceVolume.releasedPV(pv) {
			return errors.Join(err, errReleasedV1Archive)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := c.restoreReleasedV1ArchiveSource(ctx, r); err != nil {
		return err
	}
	next := r
	next.Phase = "original-restored"
	return c.advanceReleasedV1Archive(ctx, cm, next)
}

func (c client) finishReleasedV1Archive(ctx context.Context, cm object, r releasedV1ArchiveRecord) error {
	if r.Phase != "original-restored" {
		return errReleasedV1Archive
	}
	if err := c.currentReleasedV1Archive(ctx, r); err != nil {
		return err
	}
	a, err := r.assets()
	if err != nil {
		return err
	}
	if err := c.verifyReleasedV1ArchiveDetached(ctx, r); err != nil {
		return err
	}
	for _, step := range []struct {
		resource, api, kind, path string
		id                        benchmarkResource
	}{
		{"configmap", "v1", "ConfigMap", "/api/v1/namespaces/" + a.scope() + "/configmaps/", r.Gate},
		{"ciliumnetworkpolicies.cilium.io", "cilium.io/v2", "CiliumNetworkPolicy",
			"/apis/cilium.io/v2/namespaces/" + a.scope() + "/ciliumnetworkpolicies/", r.Policy},
	} {
		current, err := c.get(ctx, step.resource, a.scope(), step.id.Name, true)
		if err != nil {
			return err
		}
		if current == nil {
			continue
		}
		if !recoveredNativeObject(current, step.api, step.kind, a.scope()) || benchmarkIdentity(current) != step.id ||
			text(current, "metadata", "annotations", releasedV1ArchiveOwner) != a.owner() {
			return errReleasedV1Archive
		}
		if err := removeScratch(ctx, c, r.AttemptSource, step.resource, a.scope(), step.path+step.id.Name, current); err != nil {
			return err
		}
	}
	next := r
	next.Phase = "complete"
	return c.advanceReleasedV1Archive(ctx, cm, next)
}
