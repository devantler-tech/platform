package main

import (
	"context"
	"errors"
	"reflect"
)

func proveFleetDMCopyMounts(ctx context.Context, c client, record fleetDMCutoverRecord, created, policy object,
	disks []cnpgRecoveryDiskBinding,
) (object, recoveryCiliumDatapath, error) {
	var noNetwork recoveryCiliumDatapath
	if c.context != "admin@prod" || !record.valid() || record.Copy.Pod == (benchmarkResource{}) ||
		benchmarkIdentity(created) != record.Copy.Pod {
		return nil, noNetwork, errFleetDMCopyQuiescence
	}
	stage, original := record.Witness.Stage, record.Witness.Original
	name := fleetDMCopyPodStem + record.Run
	pod, err := c.get(ctx, "pod", fleetDMNamespace, name, false)
	if err != nil {
		return nil, noNetwork, err
	}
	if err := c.checkFleetDMCopyTerminal(ctx, record, pod); err != nil {
		return nil, noNetwork, err
	}
	desired := fleetDMMySQLCopyPod(record.Run, record.Source, stage.Node, stage.Claim.Name)
	expected, err := c.expectedCopyPodTopology(ctx, pod, desired, stage.Node)
	if err != nil || !matchStorageCopyVolumePod(pod, created, expected, fleetDMNamespace, fleetDMCopyOwner) ||
		text(pod, "spec", "nodeName") != stage.Node ||
		!reflect.DeepEqual(value(pod, "spec", "nodeSelector"), value(desired, "spec", "nodeSelector")) {
		return nil, noNetwork, errors.Join(err, errFleetDMCopyQuiescence)
	}
	if err := proveFleetDMCopyMountStorage(ctx, c, record, pod, disks); err != nil {
		return nil, noNetwork, err
	}
	helm, err := c.get(ctx, "helmrelease", fleetDMNamespace, fleetDMNamespace, false)
	if err != nil || !fleetDMOwnedPause(helm, original.HelmRelease, record.Run, record.Source) {
		return nil, noNetwork, errors.Join(err, errFleetDMMySQLPause)
	}
	sts, err := c.get(ctx, "statefulset", fleetDMNamespace, fleetDMMySQLController, false)
	if err != nil || !(fleetDMClaimRebind{Source: original, Stage: stage}).controllerStopped(helm, sts) {
		return nil, noNetwork, errors.Join(err, errFleetDMCopyQuiescence)
	}
	network, err := fleetDMCopyIsolation.observe(ctx, c, pod, policy, record.Run, stage.Node)
	if err != nil {
		return nil, noNetwork, err
	}
	if err := sourceCurrent(ctx, c.run, record.AttemptSource); err != nil {
		return nil, noNetwork, err
	}
	return pod, network, nil
}

func proveFleetDMCopyMountStorage(ctx context.Context, c client, record fleetDMCutoverRecord, pod object, disks []cnpgRecoveryDiskBinding) error {
	stage, original := record.Witness.Stage, record.Witness.Original.Volume
	pods, err := c.list(ctx, "pods", fleetDMNamespace)
	if err != nil {
		return err
	}
	copyPods := 0
	for _, consumer := range pods {
		readsSource, hasDestination := podReferencesClaim(consumer, original.Claim), podReferencesClaim(consumer, stage.Claim.Name)
		if benchmarkIdentity(consumer) == benchmarkIdentity(pod) {
			if !readsSource || !hasDestination {
				return errFleetDMCopyQuiescence
			}
			copyPods++
		} else if readsSource || hasDestination {
			return errFleetDMCopyQuiescence
		}
	}
	if copyPods != 1 {
		return errFleetDMCopyQuiescence
	}
	sourceClaim, err := c.get(ctx, "persistentvolumeclaim", fleetDMNamespace, fleetDMMySQLClaim, false)
	if err != nil {
		return err
	}
	sourcePV, err := c.get(ctx, "persistentvolume", "", original.PV, false)
	if err != nil || !fleetDMCopyOriginalBinding(original, sourceClaim, sourcePV) {
		return errors.Join(err, errFleetDMCopyQuiescence)
	}
	attachments, err := c.list(ctx, "volumeattachments.storage.k8s.io", "")
	if err != nil {
		return err
	}
	if _, err := bindProviderVolumeAttachment(attachments, original.PV, stage.Node); err != nil {
		return err
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", fleetDMNamespace, stage.Claim.Name, false)
	if err != nil || benchmarkIdentity(claim) != stage.Claim || !matchesFleetDMStageClaim(claim, stage.Run, stage.Source) {
		return errors.Join(err, errFleetDMCopyQuiescence)
	}
	pv, volume, err := readQualifiedV2Attachment(ctx, c, claim, stage.Node, fleetDMNamespace, fleetDMMySQLSize,
		fleetDMStageBytes, disks, errFleetDMCopyQuiescence)
	if err != nil || pv != stage.PV || volume != stage.Volume {
		return errors.Join(err, errFleetDMCopyQuiescence)
	}
	return nil
}
