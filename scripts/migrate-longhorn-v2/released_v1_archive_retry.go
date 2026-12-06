package main

import (
	"context"
	"errors"
	"time"
)

func (c client) restartReleasedV1ArchiveCopy(ctx context.Context, cm object, r releasedV1ArchiveRecord) (bool, error) {
	if r.AttemptRun == r.Run {
		return false, nil
	}
	a, err := r.assets()
	if err != nil {
		return false, err
	}
	pod, err := c.get(ctx, "pod", a.scope(), r.CopyPod.Name, true)
	if err != nil || pod != nil && benchmarkIdentity(pod) != r.CopyPod {
		return false, errors.Join(err, errReleasedV1Archive)
	}
	if pod != nil && text(pod, "status", "phase") != "Failed" && text(pod, "status", "phase") != "Succeeded" &&
		value(pod, "metadata", "deletionTimestamp") == nil {
		return false, nil
	}
	_, gate, _, _, err := c.releasedV1ArchiveCopyPreflight(ctx, r)
	if err != nil {
		return false, err
	}
	if err := c.removeReleasedV1ArchivePod(ctx, a, r.AttemptSource, r.CopyPod); err != nil {
		return false, err
	}
	if err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		if err := c.verifyReleasedArchiveBackendIdle(ctx, r.SourceVolume); err != nil {
			return err
		}
		return c.verifyReleasedV1ArchiveDetached(ctx, r)
	}); err != nil {
		return false, err
	}
	if err := c.verifyReleasedArchivePods(ctx, a, benchmarkResource{}); err != nil {
		return false, err
	}
	if matchesArchiveCopyGate(gate, r, a, a.owner()) {
		if err := c.currentReleasedV1Archive(ctx, r); err != nil {
			return false, err
		}
		writeErr := c.patch(ctx, "configmap", a.scope(), gate,
			object{"op": "test", "path": "/data/state", "value": a.owner()},
			object{"op": "replace", "path": "/data/state", "value": "hold"})
		seen, err := c.get(ctx, "configmap", a.scope(), r.Gate.Name, false)
		if err != nil || !matchesArchiveCopyGate(seen, r, a, "hold") {
			return false, errors.Join(err, writeErr, errReleasedV1Archive)
		}
	}
	next := r
	next.Phase = "copy-isolation-requested"
	next.CopyPod, next.Gate, next.Policy = benchmarkResource{}, benchmarkResource{}, benchmarkResource{}
	next.CopyIsolation = recoveryCiliumDatapath{}
	if !next.valid() {
		return false, errReleasedV1Archive
	}
	return true, c.replaceReleasedV1ArchiveRecord(ctx, cm, next)
}

func (c client) verifyReleasedArchivePods(ctx context.Context, a releasedV1ArchiveAssets, allowed benchmarkResource) error {
	pods, err := c.list(ctx, "pods", a.scope())
	if err != nil {
		return err
	}
	for _, pod := range pods {
		if allowed == (benchmarkResource{}) || benchmarkIdentity(pod) != allowed ||
			text(pod, "metadata", "annotations", releasedV1ArchiveOwner) != a.owner() {
			return errReleasedV1Archive
		}
	}
	return nil
}
