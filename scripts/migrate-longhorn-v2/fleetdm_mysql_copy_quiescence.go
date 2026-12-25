package main

import (
	"context"
	"errors"
)

var errFleetDMCopyQuiescence = errors.New("both Fleet MySQL copy volumes must be idle and the original binding must be intact")

func (c client) verifyFleetDMCopyQuiescence(ctx context.Context, record fleetDMCutoverRecord) error {
	if c.context != "admin@prod" || !record.valid() {
		return errFleetDMCopyQuiescence
	}
	switch record.Phase {
	case "stop-verified", "copy-verified", "copy-detached", "rebind-requested":
	default:
		return errFleetDMCopyQuiescence
	}
	original, stage := record.Witness.Original, record.Witness.Stage
	helm, err := c.get(ctx, "helmrelease", fleetDMNamespace, fleetDMNamespace, false)
	if err != nil || !fleetDMOwnedPause(helm, original.HelmRelease, record.Run, record.Source) {
		return errors.Join(err, errFleetDMCopyQuiescence)
	}
	sts, err := c.get(ctx, "statefulset", fleetDMNamespace, fleetDMMySQLController, false)
	if err != nil || !(fleetDMClaimRebind{Source: original, Stage: stage}).controllerStopped(helm, sts) {
		return errors.Join(err, errFleetDMCopyQuiescence)
	}
	pods, err := c.list(ctx, "pods", fleetDMNamespace)
	if err != nil {
		return err
	}
	for _, pod := range pods {
		if text(pod, "metadata", "name") == fleetDMMySQLPod ||
			podReferencesClaim(pod, original.Volume.Claim) || podReferencesClaim(pod, stage.Claim.Name) {
			return errFleetDMCopyQuiescence
		}
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", fleetDMNamespace, fleetDMMySQLClaim, false)
	if err != nil {
		return err
	}
	pv, err := c.get(ctx, "persistentvolume", "", original.Volume.PV, false)
	if err != nil || !fleetDMCopyOriginalBinding(original.Volume, claim, pv) {
		return errors.Join(err, errFleetDMCopyQuiescence)
	}
	attachments, err := c.list(ctx, "volumeattachments.storage.k8s.io", "")
	if err != nil {
		return err
	}
	for _, attachment := range attachments {
		if text(attachment, "spec", "source", "persistentVolumeName") == original.Volume.PV ||
			text(attachment, "spec", "source", "inlineVolumeSpec", "csi", "volumeHandle") == original.Volume.Handle {
			return errFleetDMCopyQuiescence
		}
	}
	if err := c.verifyFleetDMStageDetached(ctx, stage); err != nil {
		return err
	}
	return sourceCurrent(ctx, c.run, record.AttemptSource)
}

func fleetDMCopyOriginalBinding(original providerVolumeClaim, claim, pv object) bool {
	if !recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", fleetDMNamespace) ||
		text(claim, "metadata", "name") != fleetDMMySQLClaim {
		return false
	}
	observed, err := selectProviderVolumeClaims([]object{pv}, []object{claim})
	if err != nil || len(observed) != 1 {
		return false
	}
	source := observed[0]
	// The binder and CSI can update resource versions while detaching.
	// The native claim, PV and backing volume must retain their identities.
	source.ClaimVersion, source.PVVersion = original.ClaimVersion, original.PVVersion
	return source == original &&
		retainedPVBinding(pv, benchmarkIdentity(pv), benchmarkIdentity(claim), fleetDMNamespace, "hcloud", hetznerCSIDriver, original.Handle)
}
