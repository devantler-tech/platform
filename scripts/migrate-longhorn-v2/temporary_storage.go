package main

import (
	"context"
	"net/netip"
	"strings"
	"time"

	cosiresource "github.com/cosi-project/runtime/pkg/resource"
	"github.com/devantler-tech/platform/internal/longhorninventory"
	talos "github.com/siderolabs/talos/pkg/machinery/client"
	"github.com/siderolabs/talos/pkg/machinery/resources/block"
)

type unusedTemporaryReader struct {
	nativeReplicaReader
	blocks                 longhorninventory.BlockCollections
	address, ephemeralUUID string
	// stagedRaw admits the pre-staged replacement's own raw volume.
	stagedRaw bool
}

// Both native block inventories are collected inside the existing hardware and
// boot bracket on EACH file observation. A partial resource list never clears
// a reset, even when its returned prefix happens to contain the original disk.
func (r unusedTemporaryReader) ListReplicas(ctx context.Context) (longhorninventory.Listing, error) {
	if err := r.verifyPartition(ctx); err != nil {
		return longhorninventory.Listing{}, err
	}
	return r.nativeReplicaReader.ListReplicas(ctx)
}

// ListStorageRoot verifies the original encrypted partition and absence of any
// allocated raw storage before reading the complete Longhorn parent directory.
func (r unusedTemporaryReader) ListStorageRoot(ctx context.Context) (longhorninventory.Listing, error) {
	if err := r.verifyPartition(ctx); err != nil {
		return longhorninventory.Listing{}, err
	}
	reader, ok := r.nativeReplicaReader.(nativeStorageRootReader)
	if !ok {
		return longhorninventory.Listing{}, errInventory
	}
	return reader.ListStorageRoot(ctx)
}

// ListBlockLayout preserves the native reader's complete typed layout report and
// refuses a reader that cannot provide that observation capability.
func (r unusedTemporaryReader) ListBlockLayout(ctx context.Context) (longhorninventory.BlockLayoutReport, error) {
	reader, ok := r.nativeReplicaReader.(nativeBlockLayoutReader)
	if !ok {
		return longhorninventory.BlockLayoutReport{}, errInventory
	}
	return reader.ListBlockLayout(ctx)
}

// verifyPartition reads both bounded native block collections on the fixed node
// under one deadline; partial results or a changed partition withhold clearance.
func (r unusedTemporaryReader) verifyPartition(ctx context.Context) error {
	address, addressErr := netip.ParseAddr(r.address)
	if ctx.Err() != nil || r.blocks == nil || r.nativeReplicaReader == nil || r.ephemeralUUID == "" || addressErr != nil || address.String() != r.address || !netip.MustParsePrefix("10.0.0.0/16").Contains(address) {
		return errInventory
	}
	ctx, cancel := context.WithTimeout(talos.WithNode(ctx, r.address), 15*time.Second)
	defer cancel()
	statuses, err := r.blocks.List(ctx, block.NewVolumeStatus(block.NamespaceName, "").Metadata())
	if err != nil || ctx.Err() != nil {
		return errInventory
	}
	discovered, err := r.blocks.List(ctx, block.NewDiscoveredVolume(block.NamespaceName, "").Metadata())
	if err != nil || ctx.Err() != nil || verifyTemporaryPartition(statuses, discovered, r.ephemeralUUID, r.stagedRaw) != nil {
		return errInventory
	}
	return nil
}

// verifyUnusedTemporaryPartition requires the original ready encrypted partition
// and complete physical absence of raw or user storage. A failed raw request is
// unallocated only if its previous phase and every allocation field prove that.
func verifyUnusedTemporaryPartition(statuses, discovered cosiresource.List, ephemeralUUID string) error {
	return verifyTemporaryPartition(statuses, discovered, ephemeralUUID, false)
}

// verifyTemporaryPartition applies that proof. With stagedRaw, the only raw or
// user storage allowed is the pool's own staged raw volume: ready, encrypted,
// exactly the staging size, beside EPHEMERAL on the same disk, and matched by
// exactly one discovered partition.
func verifyTemporaryPartition(statuses, discovered cosiresource.List, ephemeralUUID string, stagedRaw bool) error {
	if ephemeralUUID == "" || len(statuses.Items) == 0 || len(statuses.Items) > 128 || len(discovered.Items) == 0 || len(discovered.Items) > 512 {
		return errInventory
	}
	seen := map[string]bool{}
	var original, raw *block.VolumeStatusSpec
	for _, item := range statuses.Items {
		volume, ok := item.(*block.VolumeStatus)
		if !ok || volume == nil || volume.Metadata().Namespace() != block.NamespaceName || volume.Metadata().Phase() != cosiresource.PhaseRunning || seen[volume.Metadata().ID()] {
			return errInventory
		}
		id := volume.Metadata().ID()
		seen[id] = true
		spec := volume.TypedSpec()
		if id == "EPHEMERAL" {
			original = spec
		}
		if stagedRaw && id == "r-longhorn" {
			raw = spec
			continue
		}
		if strings.HasPrefix(id, "r-") || strings.HasPrefix(id, "u-") {
			unallocated := spec.Phase == block.VolumePhaseWaiting || spec.Phase == block.VolumePhaseFailed && (spec.PreFailPhase == block.VolumePhaseWaiting || spec.PreFailPhase == block.VolumePhaseMissing)
			if id != "r-longhorn" || !unallocated || spec.Type != block.VolumeTypePartition || spec.Location != "" || spec.MountLocation != "" || spec.ParentLocation != "" || spec.UUID != "" || spec.PartitionUUID != "" || spec.PartitionIndex != 0 || spec.Size != 0 {
				return errInventory
			}
		}
	}
	// A staged replacement may still be on the boot that created EPHEMERAL, so
	// Talos has not recorded its UUID; its discovered partition must carry it.
	if original == nil || original.Phase != block.VolumePhaseReady || original.Type != block.VolumeTypePartition ||
		original.UUID != ephemeralUUID && (!stagedRaw || original.UUID != "") ||
		original.Location == "" || original.ParentLocation == "" || !strings.HasPrefix(original.MountLocation, "/dev/dm-") ||
		original.EncryptionProvider != block.EncryptionProviderLUKS2 || !original.EncryptionLockedToState ||
		len(original.ConfiguredEncryptionKeys) != 1 || original.ConfiguredEncryptionKeys[0] != "nodeID" || original.Size < 136<<30 {
		return errInventory
	}
	if stagedRaw && !stagedRawVolume(raw, original) {
		return errInventory
	}
	seen = map[string]bool{}
	found, rawFound := false, false
	for _, item := range discovered.Items {
		volume, ok := item.(*block.DiscoveredVolume)
		if !ok || volume == nil || volume.Metadata().Namespace() != block.NamespaceName || volume.Metadata().Phase() != cosiresource.PhaseRunning || seen[volume.Metadata().ID()] {
			return errInventory
		}
		seen[volume.Metadata().ID()] = true
		spec := volume.TypedSpec()
		if stagedRaw && spec.PartitionLabel == "r-longhorn" {
			if rawFound || spec.DevPath != raw.Location || spec.ParentDevPath != raw.ParentLocation || spec.Size != raw.Size ||
				spec.PartitionUUID == "" || !strings.EqualFold(spec.PartitionUUID, raw.PartitionUUID) {
				return errInventory
			}
			rawFound = true
			continue
		}
		if spec.DevPath == "" || spec.Size == 0 || strings.HasPrefix(spec.PartitionLabel, "r-") || strings.HasPrefix(spec.PartitionLabel, "u-") {
			return errInventory
		}
		if spec.PartitionLabel == "EPHEMERAL" {
			if found || spec.DevPath != original.Location || spec.ParentDevPath != original.ParentLocation || spec.Size != original.Size || spec.PartitionUUID == "" ||
				original.UUID == "" && (spec.UUID == "" || !strings.EqualFold(spec.UUID, ephemeralUUID)) {
				return errInventory
			}
			found = true
		}
	}
	if !found || stagedRaw && !rawFound {
		return errInventory
	}
	return nil
}

// stagedRawVolume accepts only the pool's ready, encrypted raw partition at
// exactly the staging size, on EPHEMERAL's disk but not EPHEMERAL itself.
func stagedRawVolume(raw, ephemeral *block.VolumeStatusSpec) bool {
	return raw != nil && raw.Phase == block.VolumePhaseReady && raw.Type == block.VolumeTypePartition && raw.Size == stagingRawDiskGiB<<30 &&
		raw.Location != "" && raw.Location != ephemeral.Location && raw.ParentLocation == ephemeral.ParentLocation &&
		strings.HasPrefix(raw.MountLocation, "/dev/dm-") && raw.MountLocation != ephemeral.MountLocation && raw.PartitionUUID != "" &&
		raw.EncryptionProvider == block.EncryptionProviderLUKS2 && raw.EncryptionLockedToState &&
		len(raw.ConfiguredEncryptionKeys) == 1 && raw.ConfiguredEncryptionKeys[0] == "nodeID"
}
