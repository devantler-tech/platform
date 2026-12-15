package main

import (
	"context"
	"errors"
	"strconv"
)

func (j corootApplicationCutoverJournal) verifyCopyInputs(ctx context.Context, disks []cnpgRecoveryDiskBinding) error {
	r := j.record
	if !r.valid() || j.client.readProviderVolume == nil || r.CopyPod.UID == "" {
		return errCorootApplicationCopy
	}
	member := r.Stage.Before.Members[r.Stage.Ordinal]
	source, claimErr := j.client.get(ctx, "persistentvolumeclaim", member.Source.Namespace, member.Source.Claim, false)
	pv, pvErr := j.client.get(ctx, "persistentvolume", "", member.Source.PV, false)
	observed, err := validateCorootApplicationProviderClaim(member.Source.Claim, source, pv)
	observed.ClaimVersion, observed.PVVersion = member.Source.ClaimVersion, member.Source.PVVersion
	if claimErr != nil || pvErr != nil || err != nil || observed != member.Source {
		return errors.Join(claimErr, pvErr, err, errCorootApplicationCopy)
	}
	epoch, err := readProviderStatsEpoch(ctx, j.client, member.Node.Name)
	if err != nil || epoch.UID != member.Node.UID || epoch.BootID != member.BootID || epoch.ProviderID != member.ProviderID {
		return errors.Join(err, errCorootApplicationCopy)
	}
	provider, err := j.client.readProviderVolume(ctx, member.Source.Handle)
	if err != nil || !corootApplicationProviderAttached(provider, member.Source, epoch.ProviderID) {
		return errors.Join(err, errCorootApplicationCopy)
	}
	destination, err := j.client.get(ctx, "persistentvolumeclaim", r.Stage.Claim.Namespace, r.Stage.Claim.Name, false)
	if err != nil || benchmarkIdentity(destination) != r.Stage.Claim ||
		!matchesCorootApplicationStageClaim(destination, corootApplicationStageClaim(r.Stage.Run, r.Stage.Source)) {
		return errors.Join(err, errCorootApplicationCopy)
	}
	targetPV, targetVolume, err := readQualifiedV2Attachment(ctx, j.client, destination, member.Node.Name,
		corootApplicationNamespace, corootApplicationVolumeSize, strconv.FormatUint(10*recoveryGiB, 10), disks, errCorootApplicationCopy)
	if err != nil || targetPV != r.Stage.PV || targetVolume != r.Stage.Volume {
		return errors.Join(err, errCorootApplicationCopy)
	}
	pods, err := j.client.list(ctx, "pods", corootApplicationNamespace)
	if err != nil || !corootApplicationCopySoleConsumer(pods, r.CopyPod, member.Source.Claim, r.Stage.Claim.Name) {
		return errors.Join(err, errCorootApplicationCopy)
	}
	attachments, err := j.client.list(ctx, "volumeattachments.storage.k8s.io", "")
	if err != nil || !corootApplicationCopyAttachments(attachments, member, r.Stage) {
		return errors.Join(err, errCorootApplicationCopy)
	}
	return nil
}

func corootApplicationCopySoleConsumer(pods []object, copyID benchmarkResource, source, destination string) bool {
	if source == "" || destination == "" || source == destination ||
		!recoveredStorageInventory(pods, "v1", "Pod", corootApplicationNamespace) {
		return false
	}
	copies := 0
	for _, pod := range pods {
		usesSource, usesDestination := podReferencesClaim(pod, source), podReferencesClaim(pod, destination)
		if !usesSource && !usesDestination {
			continue
		}
		if benchmarkIdentity(pod) != copyID || !usesSource || !usesDestination ||
			value(pod, "metadata", "deletionTimestamp") != nil {
			return false
		}
		copies++
	}
	return copies == 1
}

func corootApplicationCopyAttachments(attachments []object, member corootApplicationMember, stage corootApplicationStageRecord) bool {
	if !recoveredStorageInventory(attachments, "storage.k8s.io/v1", "VolumeAttachment", "") ||
		member.Source.PV == "" || stage.PV.Name == "" || member.Source.PV == stage.PV.Name {
		return false
	}
	expected := map[string]string{member.Source.PV: hetznerCSIDriver, stage.PV.Name: "driver.longhorn.io"}
	seen := map[string]bool{}
	for _, attachment := range attachments {
		pv := text(attachment, "spec", "source", "persistentVolumeName")
		driver, selected := expected[pv]
		if !selected {
			continue
		}
		if seen[pv] || text(attachment, "spec", "attacher") != driver ||
			text(attachment, "spec", "nodeName") != member.Node.Name ||
			value(attachment, "status", "attached") != true {
			return false
		}
		seen[pv] = true
	}
	return len(seen) == len(expected)
}
