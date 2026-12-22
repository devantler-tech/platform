package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/devantler-tech/platform/internal/longhorninventory"
)

type temporaryPreparation struct {
	preparation
	reader  inventoryReaderFactory
	staging bool
	// redundancy replaces the three-copy rule only while replacing a lost
	// member, whose missing copies are exactly explained by that loss.
	redundancy func(inventory) error
	// budget replaces the capacity budget only while replacing a lost
	// member, which receives the V2 copies each survivor already holds.
	budget func(inventory) error
	// preStaged admits a replacement member that its pool created with the
	// staging layout, whose raw volume already exists but was never registered.
	preStaged bool
}

func (p temporaryPreparation) capacityBudget(s inventory) error {
	if p.budget != nil {
		return p.budget(s)
	}
	if p.staging {
		return verifyStagingBudget(s)
	}
	return verifyRebuildBudget(p.target, s)
}

func (p temporaryPreparation) storageRedundancy(s inventory) error {
	if p.redundancy != nil {
		return p.redundancy(s)
	}
	return verifyRedundancy(s)
}

// temporaryRecoveryGate carries only source-defined descriptions, so the
// readiness timeout can report the last failed check without native diagnostics.
type temporaryRecoveryGate string

func (g temporaryRecoveryGate) Error() string { return "temporary recovery waiting for " + string(g) }
func (g temporaryRecoveryGate) Unwrap() error { return errInventory }

// prepare advances the separately journaled unused-worker profile, recording reset
// intent before its single request and accepting recovery only after native proof.
// A resumed reset request observes recovery without issuing another reset.
func (p *temporaryPreparation) prepare(ctx context.Context) error {
	if err := p.beginUnused(ctx); err != nil {
		return err
	}
	if p.j.Phase == "evacuating" {
		if err := p.protectUnusedCapacity(ctx); err != nil {
			return err
		}
		n, _, err := p.node(ctx, true)
		if err != nil {
			return err
		}
		fence := text(n, "metadata", "annotations", fenceAnnotation)
		if (fence != "" && fence != p.name) || (value(n, "spec", "unschedulable") == true && fence != p.name) {
			return errInventory
		}
		patch := append(annotationPatch(n, p.name), object{"op": "add", "path": "/spec/unschedulable", "value": true})
		if err = p.mutate(ctx, "node", "", n, patch...); err != nil {
			return err
		}
		if err = p.advance(ctx, "draining"); err != nil {
			return err
		}
	}
	if p.j.Phase == "draining" {
		if err := p.resetUnused(ctx); err != nil {
			return err
		}
	}
	if p.j.Phase == "reset-requested" {
		var checkErr error
		restoreAttempted := false
		if err := waitReady(ctx, func(ctx context.Context) error {
			var recovered unusedTemporaryPostState
			recovered, checkErr = p.unusedPostState(ctx)
			if checkErr == replacedStagingLayout {
				if restoreAttempted {
					return errors.Join(errReadinessTerminal, checkErr)
				}
				restoreAttempted = true
				if err := p.restoreRebuiltStagingLayout(ctx, recovered.node); err != nil {
					checkErr = nil
					return errors.Join(errReadinessTerminal, err)
				}
				_, checkErr = p.unusedPostState(ctx)
			}
			return checkErr
		}); err != nil {
			var gate temporaryRecoveryGate
			if errors.As(checkErr, &gate) {
				return errors.Join(err, gate)
			}
			return err
		}
		var stagedUUID string
		if p.retainsRaw() {
			var err error
			stagedUUID, err = p.reopenRetained(ctx)
			if err != nil {
				return err
			}
		}
		observed, err := p.unusedPostState(ctx)
		if err != nil {
			return err
		}
		n := observed.node
		if p.staging && !p.retainsRaw() {
			stagedUUID = observed.rawUUID
		}
		fence := text(n, "metadata", "annotations", fenceAnnotation)
		if fence == p.name && value(n, "spec", "unschedulable") == true {
			if err = p.mutate(ctx, "node", "", n, object{"op": "add", "path": "/spec/unschedulable", "value": false}, object{"op": "remove", "path": "/metadata/annotations/" + strings.ReplaceAll(fenceAnnotation, "/", "~1")}); err != nil {
				return err
			}
		} else if fence != "" || value(n, "spec", "unschedulable") == true {
			return errInventory
		}
		if err = p.advanceWithStage(ctx, "prepared", stagedUUID); err != nil {
			return err
		}
	}
	if p.j.Phase != "prepared" {
		return errInventory
	}
	observed, err := p.unusedPostState(ctx)
	if err != nil || value(observed.node, "spec", "unschedulable") == true || text(observed.node, "metadata", "annotations", fenceAnnotation) != "" {
		return errInventory
	}
	s, err := p.c.snapshot(ctx)
	if err != nil {
		return err
	}
	if err = p.unusedCapacity(s, true); err != nil {
		return err
	}
	if err = p.storageRedundancy(s); err != nil {
		return err
	}
	fmt.Println("Unused temporary worker recovered with encrypted raw storage; Longhorn storage remains fenced and unregistered.")
	return nil
}

// unusedCapacity checks the fixed pool roster, reserved migration budget and
// hugepage capacity, tolerating only this journal's own cordon during preparation.
// Once pinned, every temporary pool member must retain the migration-owned pin.
func (p temporaryPreparation) unusedCapacity(s inventory, pinned bool) error {
	if err := p.capacityBudget(s); err != nil {
		return err
	}
	nodes := s.nodes
	for _, n := range nodes {
		if text(n, "metadata", "name") == p.target && value(n, "spec", "unschedulable") == true {
			var err error
			nodes, err = temporaryInventoryNodes(nodes, &p.j)
			if err != nil {
				return err
			}
			break
		}
	}
	if err := verifyCapacityRoster(nodes, p.pools, false); err != nil {
		return err
	}
	for _, n := range nodes {
		role := text(n, "metadata", "labels", migrationPoolLabel)
		if role != "" {
			owner, pin := text(n, "metadata", "annotations", capacityOwnerAnnotation), text(n, "metadata", "annotations", scaleDownDisabled)
			if (owner != "" && owner != capacityOwnerValue) || (pin != "" && pin != "true") || (pinned && (owner != capacityOwnerValue || pin != "true")) {
				return errInventory
			}
		}
		if role != "" || inventoryTarget.MatchString(text(n, "metadata", "name")) {
			if !hugepagesReady(n) {
				return errInventory
			}
		}
	}
	return nil
}

// beginUnused binds the fixed selection to its original physical and storage
// identities. New journals require a cleaned baseline and positive empty-storage
// evidence; existing journals must pass profile-specific adoption checks.
func (p *temporaryPreparation) beginUnused(ctx context.Context) error {
	cm, _, err := p.readRecord(ctx)
	if err != nil {
		return err
	}
	if cm != nil {
		if err = p.claimRecord(ctx, journal{}); err != nil {
			return err
		}
		p.staging = p.j.StagingLayout
		n, _, nodeErr := p.node(ctx, true)
		if nodeErr != nil {
			return nodeErr
		}
		lh, storageErr := p.storageNode(ctx)
		if storageErr != nil || !unusedStorageFenced(lh) {
			return errInventory
		}
		if (p.j.Phase == "evacuating" || p.j.Phase == "draining") && text(n, "status", "nodeInfo", "bootID") != p.j.OriginalBootID {
			return errInventory
		}
		return nil
	}
	s, err := p.c.snapshot(ctx)
	if err != nil {
		return err
	}
	if err = p.unusedCapacity(s, false); err != nil {
		return err
	}
	if err = p.storageRedundancy(s); err != nil {
		return err
	}
	if err = requireBenchmarkBaseline(ctx, p.c, s.nodes); err != nil {
		return err
	}
	c := p.c
	c.inventoryPools = p.pools
	_, n, err := c.inventoryProjection(ctx, p.temporarySelection)
	if err != nil || text(n, "metadata", "name") != p.target || value(n, "spec", "unschedulable") == true || text(n, "metadata", "annotations", fenceAnnotation) != "" {
		return errInventory
	}
	lh, err := p.c.get(ctx, "nodes.longhorn.io", "longhorn-system", p.target, false)
	if err != nil {
		return err
	}
	p.j = journal{Schema: 2, Target: p.target, Source: p.source, OwnerRun: p.owner, Phase: "evacuating", NodeUID: text(n, "metadata", "uid"), ProviderID: text(n, "spec", "providerID"), MachineUUID: text(n, "status", "nodeInfo", "systemUUID"), LonghornUID: text(lh, "metadata", "uid"), OriginalDisks: object{}, TemporarySelection: p.temporarySelection, OriginalBootID: text(n, "status", "nodeInfo", "bootID"), StagingLayout: p.staging, Supersedes: p.supersedes}
	_, address, err := p.node(ctx, true)
	if err != nil {
		return err
	}
	if p.retainsRaw() {
		p.j.Schema = 3
	} else if err = p.unusedLayout(ctx, address); err != nil {
		return err
	}
	eph, err := p.c.talosVolume(ctx, address, "EPHEMERAL")
	if err != nil || text(eph, "spec", "phase") != "ready" || text(eph, "spec", "encryptionProvider") != "luks2" {
		return errInventory
	}
	p.j.EphemeralUUID = text(eph, "spec", "uuid")
	if p.j.EphemeralUUID == "" && p.staging && p.preStaged {
		// Talos records a volume's UUID only when it finds the volume at boot,
		// so a replacement still on the boot that created EPHEMERAL has none.
		// Bind the LUKS container's own UUID from its discovered partition.
		factory := p.reader
		if factory == nil {
			factory = newInventoryReader
		}
		if p.j.EphemeralUUID, err = recoveredEphemeralUUID(ctx, address, eph, factory); err != nil {
			return err
		}
	}
	if p.retainsRaw() {
		receipt, err := p.observeRetainedPreparation(ctx, false, false)
		if err != nil {
			return err
		}
		if _, err = p.retainedProfile(ctx, address, receipt); err != nil {
			return err
		}
		p.j.NativeEmptyDigest = temporaryStorageDigest(receipt)
		p.j.RetainedRawUUID = receipt.retainedLayout.PartitionUUID
		p.j.RetainedExtentDigest = receipt.retainedLayout.ExtentDigest
		return p.claimRecord(ctx, p.j)
	}
	digest, _, err := p.observeUnused(ctx, false)
	if err != nil {
		return err
	}
	p.j.NativeEmptyDigest, p.j.RawVolumeAbsent = digest, true
	return p.claimRecord(ctx, p.j)
}

// unusedLayout requires the standard layout that preparation changes. A
// pre-staged replacement may instead carry the staging layout its pool
// declares, with the encrypted raw volume provisioned at first boot; the
// EPHEMERAL reset still follows and the raw volume stays unregistered.
func (p temporaryPreparation) unusedLayout(ctx context.Context, address string) error {
	raw, ephemeral, err := p.readDesiredLayout(ctx, address)
	if err != nil {
		return err
	}
	if !p.staging || !p.preStaged || verifyStagingLayout(raw, ephemeral) != nil {
		return verifyDesiredLayout(raw, ephemeral)
	}
	rawVolume, err := p.c.talosVolume(ctx, address, "r-longhorn")
	if err != nil {
		return err
	}
	ephemeralVolume, err := p.c.talosVolume(ctx, address, "EPHEMERAL")
	if err != nil {
		return err
	}
	return verifyEncryptedRawDisk(rawVolume, ephemeralVolume, stagingRawDiskGiB)
}

// observeUnused brackets complete native storage observations with current-source
// and API identity checks, then commits the original encrypted partition and
// cache-only parent directory evidence into the journal's digest.
func (p temporaryPreparation) observeUnused(ctx context.Context, owned bool) (string, bool, error) {
	receipt, err := p.observeTemporaryStorage(ctx, owned, storageLayout)
	if err != nil {
		return "", false, err
	}
	// The allocated original partition alone must cover the new 152 GiB
	// reservation and 40 GiB root minimum, with 8 GiB for geometry overhead.
	// A pre-staged replacement already holds that reservation.
	layout := receipt.BlockLayout
	staged := p.preStaged && layout.RawPhase == "ready" && layout.RawSizeBytes == stagingRawDiskGiB<<30
	if p.staging && !staged && layout.EphemeralSizeBytes < 200<<30 {
		return "", false, errors.New("native storage cannot fit the reviewed staging layout")
	}
	return temporaryStorageDigest(receipt), staged, nil
}

func temporaryStorageDigest(receipt storageRootReceipt) string {
	digest := sha256.Sum256([]byte(receipt.APIProjectionDigest + ":" + receipt.Report.Digest + ":" + receipt.BlockLayout.Digest))
	return hex.EncodeToString(digest[:])
}

func (p temporaryPreparation) observeTemporaryStorage(ctx context.Context, owned bool, scope storageObservationScope) (storageRootReceipt, error) {
	if err := sourceCurrent(ctx, p.c.run, p.source); err != nil {
		return storageRootReceipt{}, err
	}
	c := p.c
	c.inventoryPools = p.pools
	if owned {
		c.inventoryPreparation = &p.j
	}
	before, n, err := c.inventoryProjection(ctx, p.temporarySelection)
	if err != nil {
		return storageRootReceipt{}, err
	}
	if _, err = verifyNode(n, p.j, true); err != nil || before.Registered || len(before.Replicas) != 0 || before.BootID != p.j.OriginalBootID || before.StorageUID != p.j.LonghornUID {
		return storageRootReceipt{}, inventoryHeld("the node or its storage is no longer the bound, empty and unregistered member")
	}
	factory := p.reader
	if factory == nil {
		if p.temporarySelection == "temporary-v2-1" {
			factory = newInventoryReader
		} else {
			factory = func(ctx context.Context, address string) (nativeReplicaReader, func() error, error) {
				return openInventoryReader(ctx, address, p.j.EphemeralUUID, p.preStaged)
			}
		}
	}
	receipt, err := observeStorageRootScope(ctx, c, p.temporarySelection, factory, scope)
	if err != nil {
		return storageRootReceipt{}, errors.New(inventoryFailureMessage(err))
	}
	if receipt.APIProjectionDigest != before.Digest {
		return storageRootReceipt{}, inventoryHeld("the API view changed around the native observation")
	}
	if receipt.BlockLayout == nil {
		return storageRootReceipt{}, inventoryHeld("the native observation has no block layout")
	}
	if !unusedParentAbsent(receipt.Report) {
		return storageRootReceipt{}, inventoryHeld(unusedParentHeld(receipt.Report))
	}
	if err = sourceCurrent(ctx, p.c.run, p.source); err != nil {
		return storageRootReceipt{}, err
	}
	return receipt, nil
}

// unusedParentHeld names what the storage root holds beyond its unused cache
// directories: counts, flags and at most eight classified children.
func unusedParentHeld(report longhorninventory.StorageRootReport) string {
	names := report.Unexpected
	if len(names) > 8 {
		names = append(slices.Clone(names[:8]), fmt.Sprintf("+%d more", len(report.Unexpected)-8))
	}
	return fmt.Sprintf("the storage root holds more than its unused cache directories [directories=%d files=%d other=%d replicas=%t backing-images=%t unexpected=%s]",
		report.Directories, report.Files, report.OtherEntries, report.ReplicaEntryPresent, report.BackingImagesPresent, strings.Join(names, ","))
}

// Only recognized non-volume cache directories, and the V2 instance manager's
// state directory, may remain on this fixed, unregistered temporary worker. The native wrapper separately binds the
// original encrypted partition and rejects any allocated raw or user volume.
func unusedParentAbsent(report longhorninventory.StorageRootReport) bool {
	known := 0
	for _, present := range []bool{report.EngineBinariesPresent, report.MetadataPresent, report.LogsPresent, report.SocketDirectoryPresent, report.InstanceManagerStatePresent} {
		if present {
			known++
		}
	}
	return len(report.Digest) == 64 && report.Files == 0 && report.OtherEntries == 0 &&
		!report.ReplicaEntryPresent && !report.ReplicaDirectoryPresent && !report.BackingImagesPresent && report.Directories == known
}

// protectUnusedCapacity claims scale-down protection for the complete temporary
// pool through identity-bound patches and verifies the resulting pins afresh.
func (p temporaryPreparation) protectUnusedCapacity(ctx context.Context) error {
	s, err := p.c.snapshot(ctx)
	if err != nil {
		return err
	}
	if err = p.unusedCapacity(s, false); err != nil {
		return err
	}
	for _, expected := range s.nodes {
		role := text(expected, "metadata", "labels", migrationPoolLabel)
		if role == "" {
			continue
		}
		n, err := p.c.get(ctx, "node", "", text(expected, "metadata", "name"), false)
		if err != nil {
			return err
		}
		if _, err = verifyNode(n, journal{Target: text(expected, "metadata", "name"), NodeUID: text(expected, "metadata", "uid"), ProviderID: text(expected, "spec", "providerID"), MachineUUID: text(expected, "status", "nodeInfo", "systemUUID")}, true); err != nil {
			return err
		}
		view := []object{n}
		if value(n, "spec", "unschedulable") == true {
			view, err = temporaryInventoryNodes(view, &p.j)
			if err != nil {
				return err
			}
		}
		if err = verifyMigrationNode(view[0], p.pools[role]); err != nil {
			return err
		}
		annotations := maps.Clone(valueObject(n, "metadata", "annotations"))
		if annotations == nil {
			annotations = object{}
		}
		owner, pin := text(n, "metadata", "annotations", capacityOwnerAnnotation), text(n, "metadata", "annotations", scaleDownDisabled)
		if owner != "" && owner != capacityOwnerValue || pin != "" && pin != "true" {
			return errInventory
		}
		if owner == capacityOwnerValue && pin == "true" {
			continue
		}
		annotations[capacityOwnerAnnotation], annotations[scaleDownDisabled] = capacityOwnerValue, "true"
		if err = p.mutate(ctx, "node", "", n, object{"op": "add", "path": "/metadata/annotations", "value": annotations}); err != nil {
			return err
		}
	}
	current, err := p.c.snapshot(ctx)
	if err != nil {
		return err
	}
	return p.unusedCapacity(current, true)
}

// resetUnused drains through normal eviction, repeats all evacuation and native
// absence checks, and records durable intent before one EPHEMERAL-only reset.
// A lost response leaves recovery to observation rather than request replay.
func (p *temporaryPreparation) resetUnused(ctx context.Context) error {
	n, address, err := p.node(ctx, true)
	if err != nil {
		return err
	}
	if value(n, "spec", "unschedulable") != true || text(n, "metadata", "annotations", fenceAnnotation) != p.name {
		return errInventory
	}
	if err = p.checkOwner(ctx); err != nil {
		return err
	}
	if _, err = p.c.kubectl(ctx, nil, "drain", p.target, "--ignore-daemonsets", "--delete-emptydir-data", "--timeout=40m"); err != nil {
		return errors.New("temporary worker drain was blocked; no reset was requested")
	}
	for pass := range 2 {
		s, err := p.c.snapshot(ctx)
		if err != nil {
			return err
		}
		if err = p.unusedCapacity(s, true); err != nil {
			return err
		}
		if err = verifyEvacuatedWith(p.target, s, p.storageRedundancy); err != nil {
			return err
		}
		if err = requireBenchmarkBaseline(ctx, p.c, s.nodes); err != nil {
			return err
		}
		if p.retainsRaw() {
			if pass == 0 {
				err = p.closeRetainedForReset(ctx, address)
			} else {
				_, err = p.observeRetainedPreparation(ctx, true, true)
				if err == nil {
					err = p.verifyRetainedLayoutConfig(ctx, address, false)
				}
			}
			if err != nil {
				return err
			}
			continue
		}
		_, rawAlreadyPresent, err := p.observeUnused(ctx, true)
		if err != nil {
			return err
		}
		if p.staging && pass == 0 {
			if rawAlreadyPresent {
				if err = p.recordFixedStagingEphemeral(ctx); err != nil {
					return err
				}
			}
			if err = p.installStagingLayout(ctx, address, rawAlreadyPresent); err != nil {
				return err
			}
		} else if err = p.verifyUnusedLayout(ctx, address, rawAlreadyPresent); err != nil {
			return err
		}
	}
	if _, _, err = p.node(ctx, true); err != nil {
		return err
	}
	if err = p.advance(ctx, "reset-requested"); err != nil {
		return err
	}
	if err = p.checkOwner(ctx); err != nil {
		return err
	}
	_, resetErr := p.c.run(ctx, nil, "talosctl", "--nodes="+address, "reset", "--system-labels-to-wipe=EPHEMERAL", "--reboot", "--graceful=true", "--wait", "--timeout=15m")
	if resetErr != nil {
		fmt.Println("Temporary reset response was uncertain; only positive recovery can advance the journal.")
	}
	return nil
}

type unusedTemporaryPostState struct {
	node    object
	rawUUID string
}

// unusedPostState requires the original node identity with a new boot, a replaced
// encrypted EPHEMERAL partition and the separately encrypted raw volume. It also
// verifies advertised hugepages and that Longhorn storage remains unregistered.
func (p temporaryPreparation) unusedPostState(ctx context.Context) (observed unusedTemporaryPostState, err error) {
	n, address, err := p.node(ctx, true)
	if err != nil {
		return observed, temporaryRecoveryGate("the original worker and hardware identity")
	}
	status := valueObject(n, "status")
	boot := text(n, "status", "nodeInfo", "bootID")
	if !ready(status) || !hugepagesReady(n) || !inventoryBoot.MatchString(boot) || boot == p.j.OriginalBootID {
		return observed, temporaryRecoveryGate("a ready worker with huge pages and a new boot")
	}
	if p.retainsRaw() {
		if _, err = p.readRetainedRecovery(ctx, address, boot, false); err != nil && p.j.Phase == "reset-requested" {
			_, err = p.readRetainedRecovery(ctx, address, boot, true)
		}
		if err != nil {
			return observed, temporaryRecoveryGate("the retained raw partition and staged layout")
		}
		lh, err := p.storageNode(ctx)
		if err != nil || !unusedStorageFenced(lh) {
			return observed, temporaryRecoveryGate("the empty fenced Longhorn node")
		}
		current, currentAddress, err := p.node(ctx, true)
		if err != nil || currentAddress != address || text(current, "status", "nodeInfo", "bootID") != boot {
			return observed, temporaryRecoveryGate("a stable worker identity and boot")
		}
		return unusedTemporaryPostState{node: current}, nil
	}
	factory := p.reader
	if factory == nil {
		factory = newInventoryReader
	}
	reader, closeReader, err := factory(ctx, address)
	if err != nil || reader == nil || closeReader == nil {
		return observed, temporaryRecoveryGate("a node-bound native reader")
	}
	defer func() {
		if closeReader() != nil {
			observed = unusedTemporaryPostState{}
			err = temporaryRecoveryGate("clean native reader shutdown")
		}
	}()
	actualBoot, err := reader.BootID(ctx)
	if err != nil || actualBoot != boot {
		return observed, temporaryRecoveryGate("the native boot identity matching Kubernetes")
	}
	raw, err := p.c.talosVolume(ctx, address, "r-longhorn")
	if err != nil {
		return observed, temporaryRecoveryGate("readable raw volume status")
	}
	eph, err := p.c.talosVolume(ctx, address, "EPHEMERAL")
	if err != nil {
		return observed, temporaryRecoveryGate("readable EPHEMERAL volume status")
	}
	rawGiB := uint64(permanentRawDiskGiB)
	if p.staging {
		rawGiB = stagingRawDiskGiB
	}
	if err = verifyEncryptedRawDisk(raw, eph, rawGiB); err != nil {
		return observed, temporaryRecoveryGate("the expected encrypted partition geometry")
	}
	uuid, err := recoveredEphemeralUUID(ctx, address, eph, factory)
	if err != nil || p.j.EphemeralUUID == "" || strings.EqualFold(uuid, p.j.EphemeralUUID) {
		return observed, temporaryRecoveryGate("the new encrypted EPHEMERAL identity")
	}
	rawUUID := strings.ToLower(text(raw, "spec", "partitionUUID"))
	if p.staging && (!inventoryBoot.MatchString(rawUUID) || strings.EqualFold(rawUUID, uuid) ||
		p.j.PreparedRawUUID != "" && !strings.EqualFold(p.j.PreparedRawUUID, rawUUID)) {
		return observed, temporaryRecoveryGate("the expected distinct raw GPT partition")
	}
	recheckedBoot, err := reader.BootID(ctx)
	if err != nil || recheckedBoot != actualBoot {
		return observed, temporaryRecoveryGate("the same native boot after reading storage")
	}
	lh, err := p.storageNode(ctx)
	if err != nil {
		return observed, temporaryRecoveryGate("the original Longhorn node identity")
	}
	if !unusedStorageFenced(lh) {
		return observed, temporaryRecoveryGate("the empty fenced Longhorn node")
	}
	return unusedTemporaryPostState{node: n, rawUUID: rawUUID}, p.verifyRecoveredLayout(ctx, address)
}

// unusedStorageFenced accepts only an empty Longhorn node whose scheduling is
// disabled, eviction is requested and storage enablement has not been applied.
func unusedStorageFenced(lh object) bool {
	disks, ok := value(lh, "spec", "disks").(map[string]any)
	diskStatus, statusOK := value(lh, "status", "diskStatus").(map[string]any)
	return ok && statusOK && len(disks) == 0 && len(diskStatus) == 0 && value(lh, "spec", "allowScheduling") == false && value(lh, "spec", "evictionRequested") == true && text(lh, "metadata", "labels", migrationEnabledLabel) == ""
}
