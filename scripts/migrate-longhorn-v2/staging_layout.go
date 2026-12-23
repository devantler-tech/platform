package main

import (
	"context"
	_ "embed"
	"errors"
	"strings"
	"time"
)

const stagingRawDiskGiB = 144
const preStagedEphemeralMaxGiB = 149
const replacedStagingLayout = temporaryRecoveryGate("staged configuration after rollback to the standard layout")

//go:embed staging-layout.yaml
var stagingLayoutPatch string

// The raw partition already occupies its extent before this reset.
// The original relative maximum would subtract that reservation a second time.
const preStagedEphemeralPatch = `apiVersion: v1alpha1
kind: VolumeConfig
name: EPHEMERAL
provisioning:
  diskSelector:
    match: system_disk
  minSize: 40GiB
  maxSize: 149GiB
  grow: false
`

func verifyStagingBudget(s inventory) error {
	return verifyRawDiskBudget("", s, stagingRawDiskGiB)
}

func verifyStagingLayout(raw, ephemeral object) error {
	negativeMax := value(ephemeral, "spec", "provisioning", "partitionSpec", "negativeMaxSize") == true
	return verifyStagingResetLayout(raw, ephemeral, !negativeMax)
}

func verifyStagingResetLayout(raw, ephemeral object, rawAlreadyPresent bool) error {
	if rawAlreadyPresent {
		return verifyRawDiskConfig(raw, ephemeral, stagingRawDiskGiB, preStagedEphemeralMaxGiB, false)
	}
	return verifyRawDiskConfig(raw, ephemeral, stagingRawDiskGiB, stagingRawDiskGiB+8, true)
}

// Record the required recovery reader before changing the Talos profile.
func (p *temporaryPreparation) recordFixedStagingEphemeral(ctx context.Context) error {
	cm, record, err := p.readOwnedRecord(ctx)
	if err != nil {
		return err
	}
	if record.Schema != 2 || record.Phase != "draining" || !record.StagingLayout {
		return errInventory
	}
	if record.FixedStagingEphemeral {
		return nil
	}
	record.FixedStagingEphemeral = true
	return p.writeOwnedRecord(ctx, cm, record)
}

// Only an owned, drained temporary worker with positive native absence can
// request this patch. If a previous attempt already installed it, read it back
// without applying again. Configuration alone does not authorize a reset.
func (p temporaryPreparation) installStagingLayout(ctx context.Context, address string, rawAlreadyPresent bool) error {
	if !p.j.StagingLayout || p.j.Phase != "draining" || p.j.FixedStagingEphemeral != rawAlreadyPresent {
		return errInventory
	}
	raw, ephemeral, err := p.readDesiredLayout(ctx, address)
	if err != nil {
		return err
	}
	if verifyStagingResetLayout(raw, ephemeral, rawAlreadyPresent) == nil {
		return nil
	}
	if rawAlreadyPresent {
		if err = verifyStagingLayout(raw, ephemeral); err != nil {
			return err
		}
	} else if err = verifyDesiredLayout(raw, ephemeral); err != nil {
		return err
	}
	node, currentAddress, err := p.node(ctx, true)
	if err != nil || currentAddress != address || text(node, "status", "nodeInfo", "bootID") != p.j.OriginalBootID ||
		value(node, "spec", "unschedulable") != true || text(node, "metadata", "annotations", fenceAnnotation) != p.name {
		return errInventory
	}
	if err = p.checkOwner(ctx); err != nil {
		return err
	}
	patch := stagingLayoutPatch
	if rawAlreadyPresent {
		patch = preStagedEphemeralPatch
	}
	return p.applyStagingLayout(ctx, address, patch, rawAlreadyPresent)
}

func (p temporaryPreparation) applyStagingLayout(ctx context.Context, address, patch string, rawAlreadyPresent bool) error {
	applyCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, err := p.c.run(applyCtx, nil, "talosctl", "--nodes="+address, "patch", "machineconfig", "--mode=no-reboot", "--patch="+patch); err != nil {
		return errors.New("the temporary worker layout change could not be confirmed")
	}
	return waitReadyWithin(ctx, time.Minute, func(ctx context.Context) error {
		return p.verifyUnusedLayout(ctx, address, rawAlreadyPresent)
	})
}

func (p temporaryPreparation) verifyUnusedLayout(ctx context.Context, address string, rawAlreadyPresent bool) error {
	if !p.staging {
		return p.desiredLayout(ctx, address)
	}
	if p.j.FixedStagingEphemeral != rawAlreadyPresent {
		return errInventory
	}
	raw, ephemeral, err := p.readDesiredLayout(ctx, address)
	if err != nil {
		return err
	}
	return verifyStagingResetLayout(raw, ephemeral, rawAlreadyPresent)
}

func (p temporaryPreparation) verifyRecoveredLayout(ctx context.Context, address string) error {
	raw, ephemeral, err := p.readDesiredLayout(ctx, address)
	if err != nil {
		return temporaryRecoveryGate("readable Talos volume configuration")
	}
	stagingErr := verifyStagingLayout(raw, ephemeral)
	if p.j.FixedStagingEphemeral {
		stagingErr = verifyStagingResetLayout(raw, ephemeral, true)
	}
	if !p.staging && verifyDesiredLayout(raw, ephemeral) == nil || p.staging && stagingErr == nil {
		return nil
	}
	if p.staging && verifyDesiredLayout(raw, ephemeral) == nil {
		return replacedStagingLayout
	}
	return temporaryRecoveryGate("the reviewed volume configuration")
}

// Restore only a known configuration rollback after the native recovery read
// has already proven the new boot and both encrypted partitions. Recheck
// workload safety and the owner before changing configuration in place.
func (p temporaryPreparation) restoreRebuiltStagingLayout(ctx context.Context, recovered object) error {
	if !p.staging || !p.j.StagingLayout || !p.j.RawVolumeAbsent || p.j.Phase != "reset-requested" || p.retainsRaw() {
		return errInventory
	}
	s, err := p.c.snapshot(ctx)
	if err != nil || p.capacityBudget(s) != nil || verifyEvacuatedWith(p.target, s, p.storageRedundancy) != nil {
		return temporaryRecoveryGate("owned capacity and storage evacuation before restoring the layout")
	}
	if _, err = resolveAssignedResetRecovery(p.temporarySelection, s.nodes, p.pools, p.j, p.c.inventoryAssignment); err != nil {
		return temporaryRecoveryGate("the original migration pool member before restoring the layout")
	}
	previousAddress, err := workerPrivateAddress(recovered)
	if err != nil {
		return err
	}
	current, address, err := p.node(ctx, true)
	if err != nil || address != previousAddress || !ready(valueObject(current, "status")) ||
		text(current, "status", "nodeInfo", "bootID") != text(recovered, "status", "nodeInfo", "bootID") ||
		value(current, "spec", "unschedulable") != true || text(current, "metadata", "annotations", fenceAnnotation) != p.name ||
		text(current, "metadata", "annotations", capacityOwnerAnnotation) != capacityOwnerValue ||
		text(current, "metadata", "annotations", scaleDownDisabled) != "true" {
		return temporaryRecoveryGate("the recovered worker with its owned cordon and capacity pin")
	}
	if err = p.verifyRecoveredLayout(ctx, address); err != replacedStagingLayout {
		return err
	}
	if err = p.checkOwner(ctx); err != nil {
		return err
	}
	patch := stagingLayoutPatch
	if p.j.FixedStagingEphemeral {
		_, raw, found := strings.Cut(stagingLayoutPatch, "\n---\n")
		if !found {
			return errInventory
		}
		patch = preStagedEphemeralPatch + "---\n" + raw
	}
	return p.applyStagingLayout(ctx, address, patch, p.j.FixedStagingEphemeral)
}
