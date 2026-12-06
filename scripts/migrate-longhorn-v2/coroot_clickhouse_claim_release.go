package main

import (
	"context"
	"errors"
	"time"
)

func (j *corootClickHouseCutoverJournal) releaseCopiedClaims(ctx context.Context) error {
	r := j.record
	if j.client.context != "admin@prod" || (r.Phase != "copied-volumes-detached" && r.Phase != "claim-release-requested") {
		return errCorootClickHouseCutover
	}
	if err := j.proveFences(ctx); err != nil {
		return err
	}
	if err := j.verifyServingPeer(ctx); err != nil {
		return err
	}
	if r.Phase == "copied-volumes-detached" {
		claims, err := j.readReleasableClaims(ctx)
		if err != nil || len(claims) != 2 {
			return errors.Join(err, errCorootClickHouseCutover)
		}
		r.Phase = "claim-release-requested"
		if err := j.advance(ctx, r); err != nil {
			return err
		}
	}
	for _, target := range []benchmarkResource{r.Rebind.OriginalClaim, r.Rebind.StagedClaim} {
		if err := j.verifyServingPeer(ctx); err != nil {
			return err
		}
		var current object
		if err := waitReadyWithin(ctx, 90*time.Second, func(ctx context.Context) error {
			observed, err := j.readReleasableClaims(ctx)
			if err != nil {
				return err
			}
			for _, claim := range observed {
				if benchmarkIdentity(claim) == target {
					current = claim
				}
			}
			return nil
		}); err != nil {
			return err
		}
		if current != nil {
			path := "/api/v1/namespaces/" + corootClickHouseNamespace + "/persistentvolumeclaims/" + target.Name
			if err := j.client.deleteObserved(ctx, r.AttemptSource, path, current); err != nil {
				return err
			}
		}
	}
	if err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		if err := j.verifyServingPeer(ctx); err != nil {
			return errors.Join(errReadinessTerminal, err)
		}
		pending, err := j.readReleasableClaims(ctx)
		if err != nil || len(pending) != 0 {
			return errors.Join(err, errCorootClickHouseCutover)
		}
		return nil
	}); err != nil {
		return err
	}
	r = j.record
	r.Phase = "claims-released"
	return j.advance(ctx, r)
}

func (j corootClickHouseCutoverJournal) readReleasableClaims(ctx context.Context) ([]object, error) {
	binding := j.record.Rebind
	attachments, err := j.client.list(ctx, "volumeattachments.storage.k8s.io", "")
	if err != nil {
		return nil, err
	}
	for _, item := range attachments {
		name := text(item, "spec", "source", "persistentVolumeName")
		if name == binding.OriginalPV.Name || name == binding.DestinationPV.Name {
			return nil, errCorootClickHouseCutover
		}
	}
	pods, err := j.client.list(ctx, "pods", corootClickHouseNamespace)
	if err != nil {
		return nil, err
	}
	for _, pod := range pods {
		if podReferencesClaim(pod, binding.OriginalClaim.Name) || podReferencesClaim(pod, binding.StagedClaim.Name) {
			return nil, errCorootClickHouseCutover
		}
	}
	if _, err := j.readDetachedDestination(ctx); err != nil {
		return nil, err
	}
	if err := j.verifyProviderDetached(ctx); err != nil {
		return nil, err
	}
	var pending []object
	for _, target := range []struct {
		claim, pv             benchmarkResource
		class, driver, handle string
	}{
		{binding.OriginalClaim, binding.OriginalPV, "hcloud", hetznerCSIDriver, binding.ProviderID},
		{binding.StagedClaim, binding.DestinationPV, "longhorn-v2", "driver.longhorn.io", binding.Destination.Name},
	} {
		claim, err := j.client.get(ctx, "persistentvolumeclaim", corootClickHouseNamespace, target.claim.Name, true)
		if err != nil {
			return nil, err
		}
		pv, err := j.client.get(ctx, "persistentvolume", "", target.pv.Name, false)
		if err != nil || text(pv, "spec", "capacity", "storage") != corootClickHouseDataSize {
			return nil, errors.Join(err, errCorootClickHouseCutover)
		}
		if claim == nil {
			if !keeperReleasedPV(pv, target.pv, target.claim, target.class, target.driver, target.handle) {
				return nil, errCorootClickHouseCutover
			}
			continue
		}
		if !recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", corootClickHouseNamespace) ||
			benchmarkIdentity(claim) != target.claim || text(claim, "status", "phase") != "Bound" ||
			text(claim, "spec", "volumeName") != target.pv.Name || text(claim, "spec", "storageClassName") != target.class ||
			!keeperRetainedPVBinding(pv, target.pv, target.claim, target.class, target.driver, target.handle) ||
			text(pv, "status", "phase") != "Bound" {
			return nil, errCorootClickHouseCutover
		}
		pending = append(pending, claim)
	}
	return pending, nil
}

func (j corootClickHouseCutoverJournal) readDetachedDestination(ctx context.Context) (object, error) {
	binding := j.record.Rebind
	backend, err := j.client.get(ctx, "volumes.longhorn.io", "longhorn-system", binding.Destination.Name, false)
	if err != nil || !recoveredNativeObject(backend, "longhorn.io/v1beta2", "Volume", "longhorn-system") ||
		benchmarkIdentity(backend) != binding.Destination || text(backend, "spec", "dataEngine") != "v2" ||
		verifyBenchmarkDetachedBackendState(backend) != nil {
		return nil, errors.Join(err, errCorootClickHouseCutover)
	}
	native, err := j.client.get(ctx, "volumeattachments.longhorn.io", "longhorn-system", binding.Destination.Name, false)
	if err != nil || !recoveredNativeObject(native, "longhorn.io/v1beta2", "VolumeAttachment", "longhorn-system") ||
		!recoveredVolumeOwner(native, backend) || text(native, "spec", "volume") != binding.Destination.Name ||
		!absentOrEmptyMap(value(native, "spec", "attachmentTickets")) ||
		!absentOrEmptyMap(value(native, "status", "attachmentTicketStatuses")) {
		return nil, errors.Join(err, errCorootClickHouseCutover)
	}
	return backend, nil
}
