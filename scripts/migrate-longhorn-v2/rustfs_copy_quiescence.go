package main

import (
	"context"
	"errors"
)

func (c client) verifyRustFSOriginalDetached(ctx context.Context, r rustFSStageRecord) error {
	if !r.valid() || !r.Detached {
		return errRustFSCopy
	}
	if err := c.verifyV2StageConsumers(ctx, rustFSNamespace, rustFSClaim, benchmarkResource{}, errRustFSCopy); err != nil {
		return err
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", rustFSNamespace, rustFSClaim, false)
	if err != nil || benchmarkIdentity(claim) != r.Original ||
		!rustFSRetainedOriginalClaim(claim, r.OriginalPV.Name) {
		return errors.Join(err, errRustFSCopy)
	}
	pvs, err := c.list(ctx, "persistentvolumes", "")
	if err != nil {
		return err
	}
	pv, err := uniqueCSIVolumePV(pvs, r.OriginalPV, "driver.longhorn.io", r.OriginalVolume.Name, errRustFSCopy)
	if err != nil || !retainedPVBinding(pv, r.OriginalPV, r.Original, rustFSNamespace, "longhorn-wffc", "driver.longhorn.io", r.OriginalVolume.Name) ||
		text(pv, "status", "phase") != "Bound" || text(pv, "spec", "capacity", "storage") != rustFSSize {
		return errors.Join(err, errRustFSCopy)
	}
	backend, err := c.readIdleStageBackend(ctx, r.OriginalVolume, "v1", rustFSBytes, errRustFSCopy)
	if err != nil || !rustFSOriginalBackend(backend) {
		return errors.Join(err, errRustFSCopy)
	}
	return c.verifyV2StageHasNoCSIAttachment(ctx, r.OriginalPV.Name, r.OriginalVolume.Name, errRustFSCopy)
}
