package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"
)

const (
	corootClickHouseSourceGiB            = 35
	corootClickHouseMaximumGiB           = 47
	corootClickHouseResizeMargin         = 256 << 20
	corootClickHouseExpandOperation      = "expand-coroot-v2-clickhouse-source"
	corootClickHouseExpansionObservation = "observe-coroot-v2-clickhouse-expansion"
	corootClickHouseExpandAnnotation     = "storage.platform.devantler.tech/coroot-clickhouse-source-expansion"
	corootClickHouseExpandAnnotationPath = "/metadata/annotations/storage.platform.devantler.tech~1coroot-clickhouse-source-expansion"
)

var errCorootClickHouseExpansion = errors.New("the minimum ClickHouse source expansion is unverified")

func corootClickHouseExpansionSize(row corootClickHouseMergeHeadroom) (uint64, error) {
	if row.SourceBytes == nil || row.LimitBytes == nil || row.UnreservedBytes == nil || row.DiskBytes == nil ||
		row.PoolTasks == nil || row.PoolSize == nil || *row.PoolSize < 2 || *row.PoolTasks > 1 {
		return 0, fmt.Errorf("%w: merge headroom fields are incomplete or the background pool is busy", errCorootClickHouseExpansion)
	}
	if row.PostponedUnix == 0 || row.ObservedUnix < row.PostponedUnix || row.ObservedUnix-row.PostponedUnix > 15 {
		return 0, fmt.Errorf("%w: the last postponement is outside the measurement window", errCorootClickHouseExpansion)
	}
	source, limit, free, disk := *row.SourceBytes, *row.LimitBytes, *row.UnreservedBytes, *row.DiskBytes
	if disk < (corootClickHouseSourceGiB-1)*recoveryGiB || disk > corootClickHouseSourceGiB*recoveryGiB ||
		source <= limit || source > disk || free > disk {
		return 0, fmt.Errorf("%w: the measured parts or filesystem do not match the retained source", errCorootClickHouseExpansion)
	}
	// ClickHouse computes the disk-limited maximum as half the unreserved
	// space. Allow for rounded log fields and a small gap between the latest
	// postpone event and the current disk sample.
	const readingTolerance = 32 << 20
	if 2*limit > free+readingTolerance || 2*limit+readingTolerance < free || 2*source <= free {
		return 0, fmt.Errorf("%w: the reported merge limit does not corroborate current unreserved space", errCorootClickHouseExpansion)
	}
	// The estimate includes a reserve for rounding and filesystem growth.
	// The online resize still has to prove the new filesystem size live.
	bytes := 2*source + corootClickHouseResizeMargin - free
	next := corootClickHouseSourceGiB + (bytes+recoveryGiB-1)/recoveryGiB
	if next > corootClickHouseMaximumGiB {
		return 0, fmt.Errorf("%w: the required %d GiB exceeds the reviewed %d GiB maximum", errCorootClickHouseExpansion, next, corootClickHouseMaximumGiB)
	}
	return next, nil
}

type corootClickHouseExpansionRecord struct {
	Run, Source, Scope      string
	ClaimUID, PVUID, Handle string
	SizeGiB                 uint64
}

func corootClickHouseRecordedExpansion(raw string, volume providerVolumeClaim, ordinal int) uint64 {
	var record corootClickHouseExpansionRecord
	if ordinal != 0 || raw == "" || len(raw) > 1024 || json.Unmarshal([]byte(raw), &record) != nil ||
		!validBenchmarkOwner(record.Run, record.Source) || !retentionDigest.MatchString(record.Scope) ||
		record.ClaimUID != volume.ClaimUID || record.PVUID != volume.PVUID || record.Handle != volume.Handle ||
		record.SizeGiB <= corootClickHouseSourceGiB || record.SizeGiB > corootClickHouseMaximumGiB ||
		record.SizeGiB*recoveryGiB != volume.RequestedBytes {
		return 0
	}
	canonical, err := json.Marshal(record)
	if err != nil || string(canonical) != raw {
		return 0
	}
	return record.SizeGiB
}

func authorizeCorootClickHouseExpansion(getenv func(string) string) (string, error) {
	input, err := authorizeCorootKeeperOperation(getenv, corootClickHouseExpandOperation)
	if err != nil || input.Ordinal != 0 {
		return "", errCorootClickHouseExpansion
	}
	return input.Digest, nil
}

func authorizeCorootClickHouseExpansionObservation(getenv func(string) string) error {
	if getenv("LONGHORN_V2_OPERATION") != corootClickHouseExpansionObservation ||
		getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" {
		return errCorootClickHouseExpansion
	}
	return authorizeWorkflow(getenv, corootClickHouseExpansionObservation)
}

func readCorootClickHouseExpansionPlan(ctx context.Context, c client, sources corootClickHouseSourceSet) (uint64, uint64, error) {
	target, peer := sources.Members[0], sources.Members[1]
	if err := waitForCorootClickHouseTransientFetch(ctx, c, peer); err != nil {
		return 0, 0, fmt.Errorf("%w: %w", errCorootClickHouseExpansion, err)
	}
	raw, err := c.readCorootClickHouseCatalog(ctx, target, corootClickHouseQueueQuery)
	tasks, decodeErr := readClickHouseStorageRows[corootClickHouseQueueTask](raw)
	if err != nil || decodeErr != nil || len(tasks) != 1 {
		return 0, 0, fmt.Errorf("%w: the target must have exactly one qualified queue task", errCorootClickHouseExpansion)
	}
	task := tasks[0]
	if task.Kind != "MERGE_PARTS" || task.Pending != 1 || task.Executing == nil || *task.Executing != 0 ||
		task.Failed == nil || *task.Failed != 0 || task.Tries == nil || *task.Tries != 0 ||
		task.Postponed == nil || *task.Postponed == 0 || !slices.Equal(task.ErrorCodes, []uint32{0}) ||
		task.OldestUnix == 0 || task.ObservedUnix < task.OldestUnix ||
		!slices.Equal(task.PostponeReasons, []string{"PART_SIZE_LIMIT"}) {
		return 0, 0, fmt.Errorf("%w: the target task is not one idle merge postponed on part size", errCorootClickHouseExpansion)
	}
	raw, err = c.readCorootClickHouseCatalog(ctx, target, corootClickHouseMergeHeadroomQuery)
	rows, decodeErr := readClickHouseStorageRows[corootClickHouseMergeHeadroom](raw)
	if err != nil || decodeErr != nil || len(rows) != 1 {
		return 0, 0, fmt.Errorf("%w: the target did not return one complete headroom sample", errCorootClickHouseExpansion)
	}
	next, err := corootClickHouseExpansionSize(rows[0])
	if err != nil {
		return 0, 0, err
	}
	return next, *rows[0].DiskBytes, nil
}

// A healthy peer can briefly fetch a newly created part. Give that one
// observed fetch time to drain before the caller rechecks its operation's
// prerequisites. The successful result requires an empty peer queue.
func waitForCorootClickHouseTransientFetch(ctx context.Context, c client, peer corootClickHouseSource) error {
	const limit = 45 * time.Second
	unverified := errors.New("the serving peer queue is unverified or nonempty")
	err := waitReadyWithin(ctx, limit, func(ctx context.Context) error {
		raw, err := c.readCorootClickHouseCatalog(ctx, peer, corootClickHouseQueueQuery)
		if err != nil {
			return errors.Join(errReadinessTerminal, unverified)
		}
		if len(bytes.TrimSpace(raw)) == 0 {
			return nil
		}
		rows, err := readClickHouseStorageRows[corootClickHouseQueueTask](raw)
		if err != nil || len(rows) != 1 || !corootClickHousePeerFetchIsTransient(rows[0], uint32(limit/time.Second)) {
			return errors.Join(errReadinessTerminal, unverified)
		}
		return unverified
	})
	if err != nil {
		return unverified
	}
	return nil
}

func corootClickHousePeerFetchIsTransient(row corootClickHouseQueueTask, maximumAge uint32) bool {
	return row.Kind == "GET_PART" && row.Pending == 1 && row.Executing != nil && *row.Executing <= 1 &&
		row.Failed != nil && *row.Failed == 0 && row.Tries != nil && *row.Tries <= 1 &&
		row.Postponed != nil && *row.Postponed == 0 && slices.Equal(row.ErrorCodes, []uint32{0}) &&
		slices.Equal(row.PostponeReasons, []string{"NONE"}) && row.OldestUnix != 0 &&
		row.ObservedUnix >= row.OldestUnix && row.ObservedUnix-row.OldestUnix <= maximumAge
}

func verifyCorootClickHouseNativeCapacity(ctx context.Context, c client, member corootClickHouseSource, capacity uint64) error {
	if c.readProviderVolume == nil {
		return errCorootClickHouseExpansion
	}
	v := member.Volume
	node, err := c.get(ctx, "node", "", member.Node, false)
	server, known := openBaoServerID(node)
	if err != nil || !known || !recoveredNativeObject(node, "v1", "Node", "") || !ready(valueObject(node, "status")) {
		return errCorootClickHouseExpansion
	}
	disk, err := c.readProviderVolume(ctx, v.Handle)
	if err != nil || text(disk, "assignee", "type") != "server" || value(disk, "assignee", "id") != float64(server) ||
		(disk["server"] != nil && disk["server"] != float64(server)) || disk["size"] != float64(capacity) ||
		disk["status"] != "available" || text(disk, "linux_device") != "/dev/disk/by-id/scsi-0HC_Volume_"+v.Handle ||
		text(disk, "labels", "managed-by") != "csi-driver" || text(disk, "labels", "pvc-namespace") != v.Namespace ||
		text(disk, "labels", "pvc-name") != v.Claim || text(disk, "labels", "pv-name") != v.PV {
		return errCorootClickHouseExpansion
	}
	return nil
}

const corootClickHouseDiskBytesQuery = `
SELECT toString(total_space) AS TotalBytes
FROM system.disks
WHERE name = 'default' AND path = '/var/lib/clickhouse/'
LIMIT 2 FORMAT JSONEachRow`

type corootClickHouseExpansionQualification struct {
	Sources               corootClickHouseSourceSet
	Claim                 object
	Confirmation          string
	SizeGiB, OriginalDisk uint64
}

func qualifyCorootClickHouseExpansion(ctx context.Context, c client, source string) (corootClickHouseExpansionQualification, error) {
	var none corootClickHouseExpansionQualification
	if c.context != "admin@prod" || sourceCurrent(ctx, c.run, source) != nil {
		return none, errCorootClickHouseExpansion
	}
	before, err := readCorootClickHouseSources(ctx, c)
	if err != nil || before.Members[0].ExpandedGiB != 0 || before.Members[1].ExpandedGiB != 0 {
		return none, errCorootClickHouseExpansion
	}
	confirmation, err := corootClickHouseCopyConfirmation(before, 0)
	if err != nil {
		return none, err
	}
	budget, err := readCorootClickHouseBudget(ctx, c, before)
	if err != nil {
		return none, err
	}
	storageClass, err := c.get(ctx, "storageclass", "", "hcloud", false)
	if err != nil || !recoveredNativeObject(storageClass, "storage.k8s.io/v1", "StorageClass", "") ||
		text(storageClass, "metadata", "name") != "hcloud" || text(storageClass, "provisioner") != hetznerCSIDriver ||
		value(storageClass, "allowVolumeExpansion") != true {
		return none, fmt.Errorf("%w: the live storage class does not permit provider expansion", errCorootClickHouseExpansion)
	}
	target := before.Members[0]
	if err := verifyCorootClickHouseNativeCapacity(ctx, c, target, corootClickHouseSourceGiB); err != nil {
		return none, fmt.Errorf("%w: the provider did not corroborate the current attachment and capacity", err)
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", corootClickHouseNamespace, target.Volume.Claim, false)
	if err != nil || !recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", corootClickHouseNamespace) ||
		text(claim, "metadata", "uid") != target.Volume.ClaimUID || text(claim, "metadata", "resourceVersion") != target.Volume.ClaimVersion ||
		text(claim, "spec", "storageClassName") != "hcloud" || text(claim, "spec", "resources", "requests", "storage") != "35Gi" ||
		value(claim, "metadata", "annotations", corootClickHouseExpandAnnotation) != nil {
		return none, fmt.Errorf("%w: the original claim size or identity changed", errCorootClickHouseExpansion)
	}
	pv, err := c.get(ctx, "persistentvolume", "", target.Volume.PV, false)
	if err != nil || text(pv, "metadata", "uid") != target.Volume.PVUID ||
		text(pv, "metadata", "resourceVersion") != target.Volume.PVVersion || text(pv, "spec", "csi", "fsType") != "ext4" {
		return none, fmt.Errorf("%w: the original retained filesystem binding changed", errCorootClickHouseExpansion)
	}
	next, diskBytes, err := readCorootClickHouseExpansionPlan(ctx, c, before)
	if err != nil {
		return none, err
	}
	current, err := readCorootClickHouseSources(ctx, c)
	if err != nil || current != before {
		return none, fmt.Errorf("%w: either serving storage or process identity changed during measurement", errCorootClickHouseExpansion)
	}
	currentBudget, err := readCorootClickHouseBudget(ctx, c, current)
	if err != nil || currentBudget != budget || sourceCurrent(ctx, c.run, source) != nil {
		return none, fmt.Errorf("%w: the disruption budget or reviewed main changed during measurement", errCorootClickHouseExpansion)
	}
	return corootClickHouseExpansionQualification{
		Sources: before, Claim: claim, Confirmation: confirmation, SizeGiB: next, OriginalDisk: diskBytes,
	}, nil
}

func runCorootClickHouseExpansion(ctx context.Context, c client, run, source, scope string) (uint64, error) {
	if !validBenchmarkOwner(run, source) || !retentionDigest.MatchString(scope) {
		return 0, errCorootClickHouseExpansion
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	qualified, err := qualifyCorootClickHouseExpansion(ctx, c, source)
	if err != nil || qualified.Confirmation != scope {
		return 0, errors.Join(err, errCorootClickHouseExpansion)
	}
	target := qualified.Sources.Members[0]
	record := corootClickHouseExpansionRecord{
		Run: run, Source: source, Scope: scope, ClaimUID: target.Volume.ClaimUID,
		PVUID: target.Volume.PVUID, Handle: target.Volume.Handle, SizeGiB: qualified.SizeGiB,
	}
	if err := requestCorootClickHouseExpansion(ctx, c, source, qualified.Claim, record); err != nil {
		return 0, err
	}
	if err := waitReadyWithin(ctx, 7*time.Minute, func(ctx context.Context) error {
		return verifyCorootClickHouseExpansion(ctx, c, qualified.Sources, qualified.SizeGiB, qualified.OriginalDisk)
	}); err != nil {
		return 0, err
	}
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return 0, err
	}
	return qualified.SizeGiB, nil
}

func requestCorootClickHouseExpansion(ctx context.Context, c client, source string, claim object, record corootClickHouseExpansionRecord) error {
	raw, err := json.Marshal(record)
	if err != nil || len(valueObject(claim, "metadata", "annotations")) == 0 || sourceCurrent(ctx, c.run, source) != nil {
		return errCorootClickHouseExpansion
	}
	return c.patch(ctx, "persistentvolumeclaim", corootClickHouseNamespace, claim,
		object{"op": "test", "path": "/spec/resources/requests/storage", "value": "35Gi"},
		object{"op": "add", "path": corootClickHouseExpandAnnotationPath, "value": string(raw)},
		object{"op": "replace", "path": "/spec/resources/requests/storage", "value": strconv.FormatUint(record.SizeGiB, 10) + "Gi"})
}

func verifyCorootClickHouseExpansion(ctx context.Context, c client, before corootClickHouseSourceSet, next, diskBytes uint64) error {
	after, err := readCorootClickHouseSources(ctx, c)
	target, original := after.Members[0], before.Members[0]
	if err != nil || after.Controller != before.Controller || after.Generation != before.Generation || after.Revision != before.Revision ||
		after.Members[1] != before.Members[1] || target.Pod != original.Pod || target.Node != original.Node ||
		target.Process != original.Process || target.ExpandedGiB != next || target.Volume.ClaimUID != original.Volume.ClaimUID ||
		target.Volume.PVUID != original.Volume.PVUID || target.Volume.Handle != original.Volume.Handle {
		return errCorootClickHouseExpansion
	}
	if err := verifyCorootClickHouseNativeCapacity(ctx, c, target, next); err != nil {
		return err
	}
	raw, err := c.readCorootClickHouseCatalog(ctx, target, corootClickHouseDiskBytesQuery)
	rows, decodeErr := readClickHouseStorageRows[struct {
		TotalBytes uint64 `json:",string"`
	}](raw)
	if err != nil || decodeErr != nil || len(rows) != 1 ||
		rows[0].TotalBytes < diskBytes+(next-corootClickHouseSourceGiB)*recoveryGiB-corootClickHouseResizeMargin ||
		rows[0].TotalBytes > next*recoveryGiB {
		return fmt.Errorf("the original ClickHouse process has yet to see the expanded filesystem: %w", errCorootClickHouseExpansion)
	}
	current, err := readCorootClickHouseSources(ctx, c)
	if err != nil || current != after {
		return fmt.Errorf("a ClickHouse process or storage identity changed during the filesystem read: %w", errCorootClickHouseExpansion)
	}
	return nil
}
