package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"time"
)

const (
	observeCorootClickHouseOperation = "observe-coroot-v2-clickhouse"
	corootClickHouseNamespace        = "observability"
	corootClickHouseController       = "coroot-clickhouse-shard-0"
	corootClickHouseContainer        = "clickhouse-server"
	corootClickHouseImage            = "ghcr.io/coroot/clickhouse@sha256:7a7bced745cb7975ce8b249da1e08192faf8adbcc24aae45060ccc6d7c9187a3"
)

var errClickHouseV2PlacementRequired = errors.New("the ClickHouse V2 serving peer needs verified storage placement")

const corootClickHouseTablesQuery = `
SELECT database AS Database, name AS Name, engine AS Engine
FROM system.tables
WHERE database NOT IN ('system', 'INFORMATION_SCHEMA', 'information_schema')
  AND is_temporary = 0
ORDER BY database, name
LIMIT 2049
FORMAT JSONEachRow`

const corootClickHouseReplicasQuery = `
SELECT database AS Database, table AS Name, engine AS Engine,
       replica_name AS Replica, zookeeper_path AS KeeperPath,
       toString(is_readonly) AS ReadOnly, toString(is_session_expired) AS SessionExpired,
       toString(parts_to_check) AS PartsToCheck, toString(absolute_delay) AS DelaySeconds,
       active_replicas AS ActiveReplicas, total_replicas AS TotalReplicas,
       empty(last_queue_update_exception) AS QueueErrorAbsent,
       toUInt32OrZero(extract(last_queue_update_exception, '^Code: ([0-9]+)[. ]')) AS QueueErrorCode,
       toUInt8(position(last_queue_update_exception, 'cannot update queue') > 0) AS QueueReadOnlyUpdate,
       toUnixTimestamp(last_queue_update) AS LastQueueUpdateUnix,
       toUnixTimestamp(now()) AS KeeperReadAtUnix,
       arraySort(mapKeys(mapFilter((name, active) -> active = 1, replica_is_active))) AS ActiveReplicaNames,
       toString(log_max_index) AS LogMaximum, toString(log_pointer) AS LogPointer,
       toString(queue_size) AS QueueDepth, toString(future_parts) AS FutureParts,
       toString(lost_part_count) AS LostParts,
       empty(zookeeper_exception) AS KeeperErrorAbsent
FROM system.replicas
WHERE database NOT IN ('system', 'INFORMATION_SCHEMA', 'information_schema')
ORDER BY database, table
LIMIT 2049
FORMAT JSONEachRow`

const corootClickHouseKeeperErrorQuery = `
SELECT toUnixTimestamp(max(last_error_time)) AS LastErrorUnix,
       toUnixTimestamp(now()) AS ReadAtUnix
FROM system.errors
WHERE code = 999 AND remote = 0 AND value > 0
FORMAT JSONEachRow`

const corootClickHouseReadOnlyErrorQuery = `
SELECT toUnixTimestamp(max(last_error_time)) AS LastErrorUnix,
       toUnixTimestamp(now()) AS ReadAtUnix, toString(sum(value)) AS Count
FROM system.errors
WHERE code = 242 AND remote = 0 AND value > 0
FORMAT JSONEachRow`

const corootClickHouseKeeperLogQuery = `
SELECT path AS KeeperPath, numChildren AS Children,
       toString(czxid) AS Created, toString(pzxid) AS Changed
FROM system.zookeeper
WHERE path IN {keeper_roots:Array(String)} AND name = 'log'
ORDER BY path
LIMIT 2049 FORMAT JSONEachRow`

type corootClickHouseSource struct {
	Pod         benchmarkResource
	Node        string
	Volume      providerVolumeClaim
	Process     corootClickHouseProcess
	ExpandedGiB uint64                    `json:",omitempty"`
	V2          corootClickHouseV2Binding `json:",omitzero"`
}

type corootClickHouseV2Binding struct {
	Claim, PV, Volume, Cutover benchmarkResource
}

type corootClickHouseProcess struct {
	Container, StartedAt string
	Restarts             uint64
}

type corootClickHouseSourceSet struct {
	Controller benchmarkResource
	Generation float64
	Revision   string
	Members    [2]corootClickHouseSource
}

func authorizeCorootClickHouseObservation(getenv func(string) string) error {
	if getenv("LONGHORN_V2_OPERATION") != observeCorootClickHouseOperation ||
		getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" {
		return errCorootClickHouseStorage
	}
	return authorizeWorkflow(getenv, observeCorootClickHouseOperation)
}

func observeCorootClickHouse(ctx context.Context, c client, source string) (corootClickHouseStorageSummary, error) {
	var none corootClickHouseStorageSummary
	if c.context != "admin@prod" || !commandContextActive(ctx) {
		return none, errCorootClickHouseStorage
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return none, fmt.Errorf("could not verify current main before the read: %w", errCorootClickHouseStorage)
	}
	before, disks, err := readCorootClickHouseSourcesWithStorage(ctx, c, source)
	if err != nil {
		return none, fmt.Errorf("could not verify both serving members before the read: %w", errCorootClickHouseStorage)
	}
	var names [2]string
	var tables [2][]corootClickHouseTable
	var replicas [2][]corootClickHouseReplica
	for i := range before.Members {
		names[i] = before.Members[i].Pod.Name
	}
	for i, member := range before.Members {
		rawTables, err := c.readCorootClickHouseCatalog(ctx, member, corootClickHouseTablesQuery)
		if err != nil {
			return none, fmt.Errorf("table query failed for member %d: %w", i, errCorootClickHouseStorage)
		}
		tables[i], err = readClickHouseStorageRows[corootClickHouseTable](rawTables)
		if err != nil {
			return none, fmt.Errorf("invalid table response for member %d: %w", i, err)
		}
		replicas[i], err = c.readCorootClickHouseReplicas(ctx, member, names, "")
		if err != nil {
			return none, fmt.Errorf("invalid replica response for member %d: %w", i, err)
		}
	}
	summary, classificationErr := classifyCorootClickHouseStorage(names, tables, replicas)
	var queueDiagnostics []string
	if classificationErr != nil {
		queueDiagnostics = c.corootClickHouseQueueDiagnostics(ctx, before, replicas)
	}
	after, err := readCorootClickHouseSources(ctx, c, disks...)
	if err != nil || before != after {
		return none, fmt.Errorf("could not verify unchanged serving members after the read: %w", errCorootClickHouseStorage)
	}
	if sourceCurrent(ctx, c.run, source) != nil || !commandContextActive(ctx) {
		return none, fmt.Errorf("could not verify current main after the read: %w", errCorootClickHouseStorage)
	}
	if classificationErr != nil {
		if holds := quietClickHouseHoldSummary(replicas); holds != "" {
			classificationErr = fmt.Errorf("%w. Quiet Keeper checks failed on %s", classificationErr, holds)
		}
		if len(queueDiagnostics) > 0 {
			classificationErr = fmt.Errorf("%w. Queue details %s", classificationErr, strings.Join(queueDiagnostics, ". "))
		}
		return none, classificationErr
	}
	for ordinal := range summary.CopyConfirmation {
		if before.Members[ordinal].V2 != (corootClickHouseV2Binding{}) {
			continue
		}
		confirmation, err := corootClickHouseCopyConfirmation(before, ordinal)
		if err != nil {
			return none, err
		}
		summary.CopyConfirmation[ordinal] = confirmation
		summary.ProviderVolumes++
	}
	return summary, nil
}

func (c client) readCorootClickHouseReplicas(ctx context.Context, member corootClickHouseSource, members [2]string, servingOnly string) ([]corootClickHouseReplica, error) {
	rows, err := c.readCorootClickHouseReplicaSnapshot(ctx, member)
	if err != nil || !slices.ContainsFunc(rows, func(row corootClickHouseReplica) bool {
		return row.needsQuietKeeperRead() || row.hasKeeperWorkToRecheck()
	}) {
		return rows, err
	}
	for range 3 {
		confirmed, err := c.readCorootClickHouseReplicaSnapshot(ctx, member)
		if err != nil || len(confirmed) != len(rows) {
			return nil, fmt.Errorf("could not confirm current Keeper state: %w", errCorootClickHouseStorage)
		}
		retry, hardHold := false, false
		for i := range confirmed {
			if !confirmed[i].needsQuietKeeperRead() {
				retry = retry || confirmed[i].hasKeeperWorkToRecheck()
				continue
			}
			hold := quietClickHouseKeeperHold(rows[i], confirmed[i], members, servingOnly)
			confirmed[i].quietKeeperHold = hold
			confirmed[i].quietKeeperRead = hold == ""
			switch hold {
			case "":
			case clickHouseKeeperProgressUnconfirmed, clickHouseKeeperLogPending, clickHouseKeeperWorkQueued:
				retry = true
			default:
				hardHold = true
			}
		}
		if hardHold || !retry {
			return confirmed, nil
		}
		rows = confirmed
	}
	return rows, nil
}

func (c client) readCorootClickHouseReplicaSnapshot(ctx context.Context, member corootClickHouseSource) ([]corootClickHouseReplica, error) {
	raw, err := c.readCorootClickHouseCatalog(ctx, member, corootClickHouseReplicasQuery)
	if err != nil {
		return nil, err
	}
	rows, err := readClickHouseStorageRows[corootClickHouseReplica](raw)
	if err != nil || !slices.ContainsFunc(rows, corootClickHouseReplica.hasRecoverableQueueError) {
		return rows, err
	}
	if err := c.readCorootClickHouseEmptyLogs(ctx, member, rows); err != nil {
		return nil, err
	}
	// Read the local error ledger after the queue snapshot to catch errors
	// raised while that snapshot was being collected.
	for _, ledger := range []struct {
		code  uint32
		query string
	}{
		{clickHouseKeeperExceptionCode, corootClickHouseKeeperErrorQuery},
		{clickHouseReadOnlyExceptionCode, corootClickHouseReadOnlyErrorQuery},
	} {
		hasCode := func(row corootClickHouseReplica) bool {
			return row.QueueErrorCode == ledger.code && row.hasRecoverableQueueError()
		}
		if !slices.ContainsFunc(rows, hasCode) {
			continue
		}
		raw, err := c.readCorootClickHouseCatalog(ctx, member, ledger.query)
		if err != nil {
			return nil, err
		}
		times, err := readClickHouseStorageRows[corootClickHouseKeeperError](raw)
		if err != nil || len(times) != 1 {
			return nil, errCorootClickHouseStorage
		}
		for i := range rows {
			if hasCode(rows[i]) {
				rows[i].keeperError = times[0]
			}
		}
	}
	return rows, nil
}

func (c client) readCorootClickHouseEmptyLogs(ctx context.Context, member corootClickHouseSource, replicas []corootClickHouseReplica) error {
	allowed := make(map[string]bool)
	for _, row := range replicas {
		if row.hasRecoverableQueueError() && row.zeroKeeperCursor() {
			allowed[row.KeeperPath] = true
		}
	}
	logs := make(map[string]corootClickHouseEmptyLog, len(allowed))
	// Keep each typed CLI parameter within the operating system's per-argument limit.
	for batch := range slices.Chunk(slices.Sorted(maps.Keys(allowed)), 8) {
		raw, err := c.readCorootClickHouseCatalog(ctx, member, corootClickHouseKeeperLogQuery, batch...)
		if err != nil {
			return fmt.Errorf("could not read exact Keeper log nodes: %w", errCorootClickHouseStorage)
		}
		observed, err := readClickHouseStorageRows[struct {
			KeeperPath string
			Children   *int
			corootClickHouseEmptyLog
		}](raw)
		if err != nil || len(observed) != len(batch) {
			return fmt.Errorf("missing requested Keeper log nodes: %w", errCorootClickHouseStorage)
		}
		for _, log := range observed {
			if _, duplicate := logs[log.KeeperPath]; duplicate || !slices.Contains(batch, log.KeeperPath) ||
				log.Children == nil || *log.Children < 0 || !log.valid() {
				return fmt.Errorf("unverified Keeper log node: %w", errCorootClickHouseStorage)
			}
			logs[log.KeeperPath] = corootClickHouseEmptyLog{}
			if *log.Children == 0 {
				logs[log.KeeperPath] = log.corootClickHouseEmptyLog
			}
		}
	}
	for i := range replicas {
		if replicas[i].hasRecoverableQueueError() && replicas[i].zeroKeeperCursor() {
			replicas[i].emptyKeeperLog = logs[replicas[i].KeeperPath]
		}
	}
	return nil
}

func corootClickHouseKeeperRootParameter(roots []string) (string, error) {
	if len(roots) == 0 || len(roots) > 8 {
		return "", errCorootClickHouseStorage
	}
	escaped := make([]string, len(roots))
	quote := strings.NewReplacer("\\", "\\\\", "'", "\\'")
	for i, root := range roots {
		if len(root) > 4096 || root == "/" || !path.IsAbs(root) || path.Clean(root) != root || strings.ContainsAny(root, "\x00\r\n\t") {
			return "", errCorootClickHouseStorage
		}
		escaped[i] = "'" + quote.Replace(root) + "'"
	}
	return "--param_keeper_roots=[" + strings.Join(escaped, ",") + "]", nil
}

func (c client) readCorootClickHouseCatalog(ctx context.Context, member corootClickHouseSource, query string, roots ...string) ([]byte, error) {
	if c.context != "admin@prod" || member.Pod.Namespace != corootClickHouseNamespace || !isolationUID.MatchString(member.Pod.UID) ||
		(member.Pod.Name != corootClickHouseController+"-0" && member.Pod.Name != corootClickHouseController+"-1") {
		return nil, errCorootClickHouseStorage
	}
	args := []string{"exec", member.Pod.Name, "--namespace=" + corootClickHouseNamespace,
		"--container=" + corootClickHouseContainer, "--", "/usr/bin/clickhouse", "client",
		"--host=127.0.0.1", "--port=9000", "--user=default", "--readonly=1"}
	switch query {
	case corootClickHouseTablesQuery, corootClickHouseReplicasQuery, corootClickHouseKeeperErrorQuery,
		corootClickHouseReadOnlyErrorQuery, corootClickHouseQueueQuery, corootClickHouseMergeHeadroomQuery, corootClickHouseDiskBytesQuery:
		if len(roots) != 0 {
			return nil, errCorootClickHouseStorage
		}
	case corootClickHouseKeeperLogQuery:
		parameter, err := corootClickHouseKeeperRootParameter(roots)
		if err != nil {
			return nil, err
		}
		args = append(args, parameter)
	default:
		return nil, errCorootClickHouseStorage
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	// The pinned client uses the container's existing password environment.
	// Its direct loopback connection uses ClickHouse's read-only query mode.
	raw, err := c.kubectl(ctx, nil, append(args, "--query", query)...)
	if err != nil {
		return nil, errCorootClickHouseStorage
	}
	return raw, nil
}

func readCorootClickHouseSourcesWithStorage(ctx context.Context, c client, source string) (corootClickHouseSourceSet, []cnpgRecoveryDiskBinding, error) {
	sources, err := readCorootClickHouseSources(ctx, c)
	if !errors.Is(err, errClickHouseV2PlacementRequired) {
		return sources, nil, err
	}
	activation := temporaryV2Activation{c: c, source: source, pools: c.inventoryPools}
	storage, err := activation.observeRecoveryStorage(ctx, nil)
	if err != nil {
		return corootClickHouseSourceSet{}, nil, err
	}
	sources, err = readCorootClickHouseSources(ctx, c, storage.Disks...)
	if err != nil {
		return corootClickHouseSourceSet{}, nil, err
	}
	sources, err = provenCorootClickHouseSources(ctx, c, sources)
	return sources, storage.Disks, err
}

// provenCorootClickHouseSources returns the sources only when the run behind
// every member already on V2 succeeded.
func provenCorootClickHouseSources(ctx context.Context, c client, sources corootClickHouseSourceSet) (corootClickHouseSourceSet, error) {
	for ordinal, member := range sources.Members {
		if member.V2 == (corootClickHouseV2Binding{}) {
			continue
		}
		if err := proveClickHouseV2Cutover(ctx, c, member.V2, ordinal); err != nil {
			return corootClickHouseSourceSet{}, err
		}
	}
	return sources, nil
}

func readCorootClickHouseSources(ctx context.Context, c client, disks ...cnpgRecoveryDiskBinding) (corootClickHouseSourceSet, error) {
	var none, current corootClickHouseSourceSet
	sts, err := c.get(ctx, "statefulset", corootClickHouseNamespace, corootClickHouseController, false)
	if err != nil || !recoveredNativeObject(sts, "apps/v1", "StatefulSet", corootClickHouseNamespace) ||
		text(sts, "metadata", "name") != corootClickHouseController || value(sts, "spec", "replicas") != float64(2) ||
		value(sts, "status", "readyReplicas") != float64(2) || value(sts, "status", "updatedReplicas") != float64(2) {
		return none, errCorootClickHouseStorage
	}
	generation, ok := value(sts, "metadata", "generation").(float64)
	revision := text(sts, "status", "currentRevision")
	if !ok || generation < 1 || value(sts, "status", "observedGeneration") != generation ||
		revision == "" || text(sts, "status", "updateRevision") != revision {
		return none, errCorootClickHouseStorage
	}
	current.Controller, current.Generation, current.Revision = benchmarkIdentity(sts), generation, revision
	attachments, err := c.list(ctx, "volumeattachments.storage.k8s.io", "")
	if err != nil {
		return none, errCorootClickHouseStorage
	}
	for ordinal := range current.Members {
		member, err := readCorootClickHouseSource(ctx, c, current.Controller, revision, ordinal, attachments, disks...)
		if err != nil {
			return none, err
		}
		current.Members[ordinal] = member
	}
	if !corootClickHouseMembersIndependent(current.Members) {
		return none, errCorootClickHouseStorage
	}
	return current, nil
}

func readCorootClickHouseSource(ctx context.Context, c client, controller benchmarkResource, revision string,
	ordinal int, attachments []object, disks ...cnpgRecoveryDiskBinding) (corootClickHouseSource, error) {
	var none corootClickHouseSource
	name := fmt.Sprintf("%s-%d", corootClickHouseController, ordinal)
	claimName := "data-" + name
	pod, err := c.get(ctx, "pod", corootClickHouseNamespace, name, false)
	if err != nil || !corootClickHousePodUsesSource(pod, controller, revision, name, claimName) {
		return none, errCorootClickHouseStorage
	}
	process, running := corootClickHouseContainerProcess(pod)
	if !running {
		return none, errCorootClickHouseStorage
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", corootClickHouseNamespace, claimName, false)
	if err != nil || !recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", corootClickHouseNamespace) ||
		text(claim, "metadata", "name") != claimName {
		return none, errCorootClickHouseStorage
	}
	pv, err := c.get(ctx, "persistentvolume", "", text(claim, "spec", "volumeName"), false)
	if err != nil || !recoveredNativeObject(pv, "v1", "PersistentVolume", "") ||
		text(pv, "spec", "persistentVolumeReclaimPolicy") != "Retain" {
		return none, errCorootClickHouseStorage
	}
	node := text(pod, "spec", "nodeName")
	if text(claim, "spec", "storageClassName") == "longhorn-v2" && text(pv, "spec", "csi", "driver") == "driver.longhorn.io" {
		if len(disks) == 0 {
			return none, errClickHouseV2PlacementRequired
		}
		binding, err := readExistingClickHouseV2Member(ctx, c, controller, claim, node, ordinal, disks)
		if err != nil || !corootClickHouseAttachmentMatches(attachments, binding.PV.Name, "driver.longhorn.io", node) {
			return none, errCorootClickHouseStorage
		}
		return corootClickHouseSource{Pod: benchmarkIdentity(pod), Node: node, Process: process, V2: binding}, nil
	}
	volumes, err := selectProviderVolumeClaims([]object{pv}, []object{claim})
	if err != nil || len(volumes) != 1 || volumes[0].ClaimUID != text(claim, "metadata", "uid") {
		return none, errCorootClickHouseStorage
	}
	if !corootClickHouseAttachmentMatches(attachments, volumes[0].PV, hetznerCSIDriver, node) {
		return none, errCorootClickHouseStorage
	}
	expansion := text(claim, "metadata", "annotations", corootClickHouseExpandAnnotation)
	expanded := corootClickHouseRecordedExpansion(expansion, volumes[0], ordinal)
	if (expansion != "" || volumes[0].RequestedBytes != corootClickHouseSourceGiB*recoveryGiB) &&
		(expanded == 0 || providerVolumeBytes(text(claim, "spec", "resources", "requests", "storage")) != volumes[0].RequestedBytes ||
			text(claim, "spec", "storageClassName") != "hcloud" || text(pv, "spec", "csi", "fsType") != "ext4") {
		return none, errCorootClickHouseStorage
	}
	return corootClickHouseSource{Pod: benchmarkIdentity(pod), Node: node, Volume: volumes[0], Process: process, ExpandedGiB: expanded}, nil
}

func corootClickHouseAttachmentMatches(attachments []object, pv, driver, node string) bool {
	count := 0
	for _, attachment := range attachments {
		if text(attachment, "spec", "source", "persistentVolumeName") != pv {
			continue
		}
		if !recoveredNativeObject(attachment, "storage.k8s.io/v1", "VolumeAttachment", "") ||
			text(attachment, "spec", "attacher") != driver || text(attachment, "spec", "nodeName") != node ||
			value(attachment, "status", "attached") != true {
			return false
		}
		count++
	}
	return count == 1
}

// Both SQL samples must describe the same running server, including across
// an in-place container restart that leaves the Pod and its PVC unchanged.
func corootClickHouseContainerProcess(pod object) (corootClickHouseProcess, bool) {
	return readCorootContainerProcess(pod, corootClickHouseContainer, corootClickHouseImage)
}

func readCorootContainerProcess(pod object, name, imageID string) (corootClickHouseProcess, bool) {
	statuses, _ := value(pod, "status", "containerStatuses").([]any)
	if len(statuses) != 1 {
		return corootClickHouseProcess{}, false
	}
	status, _ := statuses[0].(object)
	container := text(status, "containerID")
	startedAt := text(status, "state", "running", "startedAt")
	started, timeErr := time.Parse(time.RFC3339Nano, startedAt)
	restarts, countKnown := nativeObservationUint(value(status, "restartCount"))
	if text(status, "name") != name || value(status, "ready") != true ||
		text(status, "imageID") != imageID || !postgresContainerID.MatchString(container) ||
		timeErr != nil || started.IsZero() || !countKnown {
		return corootClickHouseProcess{}, false
	}
	return corootClickHouseProcess{Container: container, StartedAt: startedAt, Restarts: restarts}, true
}

func corootClickHousePodUsesSource(pod object, controller benchmarkResource, revision, name, claim string) bool {
	if !recoveredNativeObject(pod, "v1", "Pod", corootClickHouseNamespace) || text(pod, "metadata", "name") != name ||
		text(pod, "status", "phase") != "Running" || !ready(valueObject(pod, "status")) ||
		!kubeNamespace.MatchString(text(pod, "spec", "nodeName")) ||
		text(pod, "metadata", "labels", "controller-revision-hash") != revision {
		return false
	}
	refs, _ := value(pod, "metadata", "ownerReferences").([]any)
	if len(refs) != 1 {
		return false
	}
	ref, _ := refs[0].(object)
	if text(ref, "apiVersion") != "apps/v1" || text(ref, "kind") != "StatefulSet" ||
		text(ref, "name") != controller.Name || text(ref, "uid") != controller.UID || value(ref, "controller") != true {
		return false
	}
	volumes, _ := value(pod, "spec", "volumes").([]any)
	matches := 0
	for _, raw := range volumes {
		volume, _ := raw.(object)
		if value(volume, "persistentVolumeClaim") == nil {
			continue
		}
		if text(volume, "name") != "data" || text(volume, "persistentVolumeClaim", "claimName") != claim ||
			value(volume, "persistentVolumeClaim", "readOnly") == true {
			return false
		}
		matches++
	}
	if matches != 1 {
		return false
	}
	containers, _ := value(pod, "spec", "containers").([]any)
	if len(containers) != 1 {
		return false
	}
	container, _ := containers[0].(object)
	if text(container, "name") != corootClickHouseContainer {
		return false
	}
	mounts, _ := value(container, "volumeMounts").([]any)
	const root = "/var/lib/clickhouse"
	found := false
	for _, raw := range mounts {
		mount, _ := raw.(object)
		mountPath := path.Clean(text(mount, "mountPath"))
		switch {
		case mountPath == root:
			if found || text(mount, "name") != "data" || text(mount, "mountPath") != root ||
				text(mount, "subPath") != "" || text(mount, "subPathExpr") != "" || !falseOrAbsent(value(mount, "readOnly")) {
				return false
			}
			found = true
		case !path.IsAbs(mountPath), mountPath == "/", strings.HasPrefix(mountPath, root+"/"), strings.HasPrefix(root, mountPath+"/"):
			return false
		}
	}
	return found
}
