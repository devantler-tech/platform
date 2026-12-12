package main

import (
	"context"
	"errors"
	"slices"
	"strings"
)

var errActualBudgetResidual = errors.New("the failed Actual Budget restore does not have an independently identified detached scratch volume")

type actualBudgetResidualReplica struct {
	Identity   benchmarkResource
	Node, Disk string
}

type actualBudgetResidualStorage struct {
	Run, Source, BackupUID                string
	FailedJob, FailedLogDigest            string
	Namespace, Claim, PV, Volume, Serving benchmarkResource
	ClaimSpec, PVSpec, VolumeSpec         string
	Replicas                              [3]actualBudgetResidualReplica
}

func readActualBudgetResidualStorage(ctx context.Context, c client, priorRun, priorSource string) (actualBudgetResidualStorage, error) {
	var zero actualBudgetResidualStorage
	if c.context != "admin@prod" || !validBenchmarkOwner(priorRun, priorSource) {
		return zero, errActualBudgetResidual
	}
	attempt, err := readFinishedMigrationRun(ctx, c, priorRun, priorSource)
	if err != nil || attempt.Attempt != 1 || attempt.Conclusion != "failure" || attempt.Path != ".github/workflows/prepare-longhorn-v2-node.yaml" {
		return zero, errors.Join(err, errActualBudgetResidual)
	}
	first, err := readFinishedMigrationRunAttempt(ctx, c, priorRun, priorSource, true)
	if err != nil || first != attempt {
		return zero, errors.Join(err, errActualBudgetResidual)
	}
	failedJob, failedLogDigest, err := readActualBudgetResidualFailure(ctx, c, priorRun)
	if err != nil {
		return zero, err
	}
	namespace := actualBudgetRestorePrefix + priorRun
	ns, err := c.get(ctx, "namespace", "", namespace, false)
	if err != nil || !recoveredNativeObject(ns, "v1", "Namespace", "") || text(ns, "metadata", "name") != namespace ||
		text(ns, "metadata", "labels", "storage.platform.devantler.tech/recovery-run") != priorRun ||
		text(ns, "metadata", "labels", "velero.io/exclude-from-backup") != "true" ||
		text(ns, "metadata", "labels", "pod-security.kubernetes.io/enforce") != "restricted" || text(ns, "status", "phase") != "Active" ||
		text(ns, "metadata", "annotations", "storage.platform.devantler.tech/recovery-source") != priorSource ||
		value(ns, "metadata", "ownerReferences") != nil {
		return zero, errors.Join(err, errActualBudgetResidual)
	}
	backupUID := text(ns, "metadata", "annotations", "storage.platform.devantler.tech/backup-uid")
	if !nativeRestoreUID(backupUID) {
		return zero, errActualBudgetResidual
	}
	if err := proveActualBudgetResidualInactive(ctx, c, namespace); err != nil {
		return zero, err
	}
	claims, err := c.list(ctx, "persistentvolumeclaims", namespace)
	if err != nil || len(claims) != 1 {
		return zero, errors.Join(err, errActualBudgetResidual)
	}
	claim := claims[0]
	name := text(claim, "spec", "volumeName")
	allClaims, err := c.list(ctx, "persistentvolumeclaims", "*")
	if err != nil || !hasOnlyActualBudgetResidualClaim(allClaims, benchmarkIdentity(claim), name) {
		return zero, errors.Join(err, errActualBudgetResidual)
	}
	if !benchmarkDynamicVolume.MatchString(name) {
		return zero, errActualBudgetResidual
	}
	pv, err := c.get(ctx, "persistentvolume", "", name, false)
	if err != nil {
		return zero, err
	}
	backend, err := c.get(ctx, "volumes.longhorn.io", "longhorn-system", name, false)
	if err != nil || !actualBudgetResidualBinding(namespace, claim, pv, backend) {
		return zero, errors.Join(err, errActualBudgetResidual)
	}
	serving, err := readActualBudgetResidualServingClaim(ctx, c)
	if err != nil || text(serving, "spec", "volumeName") == name || benchmarkIdentity(serving).UID == benchmarkIdentity(claim).UID {
		return zero, errors.Join(err, errActualBudgetResidual)
	}
	if err := verifyActualBudgetResidualReferences(ctx, c, namespace, pv, backend); err != nil {
		return zero, err
	}
	replicas, err := c.list(ctx, "replicas.longhorn.io", "longhorn-system")
	if err != nil || !recoveredStorageInventory(replicas, "longhorn.io/v1beta2", "Replica", "longhorn-system") {
		return zero, errors.Join(err, errActualBudgetResidual)
	}
	stopped, ok := actualBudgetResidualStoppedReplicas(name, replicas)
	if !ok {
		return zero, errActualBudgetResidual
	}
	claimSpec, claimErr := seedSpecDigest(claim)
	pvSpec, pvErr := seedSpecDigest(pv)
	volumeSpec, volumeErr := seedSpecDigest(backend)
	if err := errors.Join(claimErr, pvErr, volumeErr); err != nil {
		return zero, err
	}
	return actualBudgetResidualStorage{Run: priorRun, Source: priorSource, BackupUID: backupUID, FailedJob: failedJob, FailedLogDigest: failedLogDigest,
		Namespace: benchmarkIdentity(ns), Claim: benchmarkIdentity(claim), PV: benchmarkIdentity(pv), Volume: benchmarkIdentity(backend),
		Serving: benchmarkIdentity(serving), ClaimSpec: claimSpec, PVSpec: pvSpec, VolumeSpec: volumeSpec, Replicas: stopped}, nil
}

func readActualBudgetResidualServingClaim(ctx context.Context, c client) (object, error) {
	const servingClaim = "actual-budget-data-v2"
	claim, err := c.get(ctx, "persistentvolumeclaim", actualBudgetNamespace, servingClaim, false)
	if err != nil || !recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", actualBudgetNamespace) ||
		text(claim, "metadata", "name") != servingClaim || text(claim, "status", "phase") != "Bound" || text(claim, "spec", "storageClassName") != "longhorn-v2" {
		return nil, errors.Join(err, errActualBudgetResidual)
	}
	name := text(claim, "spec", "volumeName")
	if !benchmarkDynamicVolume.MatchString(name) {
		return nil, errActualBudgetResidual
	}
	pv, err := c.get(ctx, "persistentvolume", "", name, false)
	if err != nil || text(pv, "status", "phase") != "Bound" ||
		!retainedPVBinding(pv, benchmarkIdentity(pv), benchmarkIdentity(claim), actualBudgetNamespace, "longhorn-v2", "driver.longhorn.io", name) {
		return nil, errors.Join(err, errActualBudgetResidual)
	}
	volume, err := c.get(ctx, "volumes.longhorn.io", "longhorn-system", name, false)
	if err != nil || !recoveredNativeObject(volume, "longhorn.io/v1beta2", "Volume", "longhorn-system") ||
		text(volume, "metadata", "name") != name || text(volume, "spec", "dataEngine") != "v2" || text(volume, "status", "state") != "attached" ||
		text(volume, "status", "robustness") != "healthy" || value(volume, "spec", "numberOfReplicas") != float64(3) {
		return nil, errors.Join(err, errActualBudgetResidual)
	}
	pods, err := c.list(ctx, "pods", actualBudgetNamespace)
	if err != nil || !recoveredStorageInventory(pods, "v1", "Pod", actualBudgetNamespace) {
		return nil, errors.Join(err, errActualBudgetResidual)
	}
	consumers := 0
	for _, pod := range pods {
		if !podReferencesClaim(pod, servingClaim) {
			continue
		}
		consumers++
		if value(pod, "metadata", "deletionTimestamp") != nil || !ready(valueObject(pod, "status")) ||
			text(pod, "spec", "nodeName") != text(volume, "status", "currentNodeID") {
			return nil, errActualBudgetResidual
		}
	}
	if consumers != 1 {
		return nil, errActualBudgetResidual
	}
	return claim, nil
}

func actualBudgetResidualBinding(namespace string, claim, pv, backend object) bool {
	name := text(claim, "spec", "volumeName")
	claimID, pvID, backendID := benchmarkIdentity(claim), benchmarkIdentity(pv), benchmarkIdentity(backend)
	return namespace != actualBudgetNamespace && recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", namespace) &&
		claimID.Name == actualBudgetClaim && text(claim, "status", "phase") == "Bound" && text(claim, "spec", "storageClassName") == "longhorn-v2" &&
		text(claim, "metadata", "labels", "velero.io/restore-name") == namespace && value(claim, "metadata", "ownerReferences") == nil &&
		text(claim, "spec", "resources", "requests", "storage") == "10Gi" && text(claim, "status", "capacity", "storage") == "10Gi" &&
		value(claim, "spec", "dataSource") == nil && value(claim, "spec", "dataSourceRef") == nil && providerRWOFilesystem(claim) &&
		benchmarkDynamicVolume.MatchString(name) && pvID.Name == name && backendID.Name == name &&
		claimID.UID != pvID.UID && claimID.UID != backendID.UID && pvID.UID != backendID.UID &&
		retainedPVBinding(pv, pvID, claimID, namespace, "longhorn-v2", "driver.longhorn.io", name) &&
		text(pv, "status", "phase") == "Bound" && text(pv, "spec", "capacity", "storage") == "10Gi" && text(pv, "spec", "csi", "fsType") == "ext4" &&
		recoveredNativeObject(backend, "longhorn.io/v1beta2", "Volume", "longhorn-system") && text(backend, "spec", "dataEngine") == "v2" &&
		text(backend, "spec", "size") == "10737418240" && value(backend, "spec", "numberOfReplicas") == float64(3) && verifyBenchmarkDetachedBackendState(backend) == nil
}

func actualBudgetResidualStoppedReplicas(volume string, replicas []object) ([3]actualBudgetResidualReplica, bool) {
	var zero, found [3]actualBudgetResidualReplica
	nodes, disks := map[string]bool{}, map[string]bool{}
	for _, replica := range replicas {
		if text(replica, "spec", "volumeName") != volume {
			continue
		}
		node, disk := text(replica, "spec", "nodeID"), text(replica, "spec", "diskID")
		if len(nodes) == len(found) || !kubeName.MatchString(node) || !isolationUID.MatchString(disk) || nodes[node] || disks[disk] ||
			!recoveredNativeObject(replica, "longhorn.io/v1beta2", "Replica", "longhorn-system") ||
			text(replica, "spec", "dataEngine") != "v2" || text(replica, "status", "currentState") != "stopped" ||
			text(replica, "spec", "volumeSize") != "10737418240" {
			return zero, false
		}
		found[len(nodes)] = actualBudgetResidualReplica{Identity: benchmarkIdentity(replica), Node: node, Disk: disk}
		nodes[node], disks[disk] = true, true
	}
	if len(nodes) != len(found) {
		return zero, false
	}
	slices.SortFunc(found[:], func(a, b actualBudgetResidualReplica) int { return strings.Compare(a.Node, b.Node) })
	return found, true
}

func proveActualBudgetResidualInactive(ctx context.Context, c client, namespace string) error {
	pods, err := c.list(ctx, "pods", namespace)
	if err != nil || len(pods) != 0 {
		return errors.Join(err, errActualBudgetResidual)
	}
	restores, err := c.list(ctx, "restores.velero.io", "velero")
	if err != nil || !recoveredStorageInventory(restores, "velero.io/v1", "Restore", "velero") {
		return errors.Join(err, errActualBudgetResidual)
	}
	for _, restore := range restores {
		if actualBudgetResidualRestoreTargetsNamespace(restore, namespace) {
			return errActualBudgetResidual
		}
	}
	downloads, err := c.list(ctx, "datadownloads.velero.io", "velero")
	if err != nil || !recoveredStorageInventory(downloads, "velero.io/v2alpha1", "DataDownload", "velero") {
		return errors.Join(err, errActualBudgetResidual)
	}
	for _, download := range downloads {
		if text(download, "metadata", "labels", "velero.io/restore-name") == namespace || text(download, "spec", "targetVolume", "namespace") == namespace {
			return errActualBudgetResidual
		}
	}
	volumeRestores, err := c.list(ctx, "podvolumerestores.velero.io", "velero")
	if err != nil || !recoveredStorageInventory(volumeRestores, "velero.io/v1", "PodVolumeRestore", "velero") {
		return errors.Join(err, errActualBudgetResidual)
	}
	for _, restore := range volumeRestores {
		if text(restore, "metadata", "labels", "velero.io/restore-name") == namespace || text(restore, "spec", "pod", "namespace") == namespace {
			return errActualBudgetResidual
		}
	}
	return nil
}

func actualBudgetResidualRestoreTargetsNamespace(restore object, namespace string) bool {
	if text(restore, "metadata", "name") == namespace {
		return true
	}
	for _, target := range valueObject(restore, "spec", "namespaceMapping") {
		name, ok := target.(string)
		if !ok || name == namespace {
			return true
		}
	}
	included, _ := value(restore, "spec", "includedNamespaces").([]any)
	for _, target := range included {
		name, ok := target.(string)
		if !ok || name == namespace {
			return true
		}
	}
	return false
}

func hasOnlyActualBudgetResidualClaim(claims []object, expected benchmarkResource, pv string) bool {
	if expected.Namespace == actualBudgetNamespace || !stageResourceMatches(expected, actualBudgetClaim, expected.Namespace) ||
		!benchmarkDynamicVolume.MatchString(pv) {
		return false
	}
	found := false
	for _, claim := range claims {
		id := benchmarkIdentity(claim)
		volume := text(claim, "spec", "volumeName")
		if id.Namespace != expected.Namespace && id.UID != expected.UID && volume != pv {
			continue
		}
		if found || id != expected || volume != pv ||
			!recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", expected.Namespace) {
			return false
		}
		found = true
	}
	return found
}

func verifyActualBudgetResidualReferences(ctx context.Context, c client, namespace string, pv, backend object) error {
	name := benchmarkIdentity(pv).Name
	pvs, err := c.list(ctx, "persistentvolumes", "")
	if err != nil || !recoveredStorageInventory(pvs, "v1", "PersistentVolume", "") {
		return errors.Join(err, errActualBudgetResidual)
	}
	matched := 0
	for _, candidate := range pvs {
		if text(candidate, "spec", "claimRef", "namespace") == namespace || text(candidate, "spec", "csi", "volumeHandle") == name {
			if benchmarkIdentity(candidate) != benchmarkIdentity(pv) {
				return errActualBudgetResidual
			}
			matched++
		}
	}
	if matched != 1 {
		return errActualBudgetResidual
	}
	attachments, err := c.list(ctx, "volumeattachments.storage.k8s.io", "")
	if err != nil || !recoveredStorageInventory(attachments, "storage.k8s.io/v1", "VolumeAttachment", "") {
		return errors.Join(err, errActualBudgetResidual)
	}
	for _, attachment := range attachments {
		if text(attachment, "spec", "source", "persistentVolumeName") == name ||
			text(attachment, "spec", "source", "inlineVolumeSpec", "csi", "volumeHandle") == name {
			return errActualBudgetResidual
		}
	}
	native, err := c.get(ctx, "volumeattachments.longhorn.io", "longhorn-system", name, false)
	if err != nil || !recoveredNativeObject(native, "longhorn.io/v1beta2", "VolumeAttachment", "longhorn-system") ||
		!recoveredVolumeOwner(native, backend) || text(native, "spec", "volume") != name ||
		!absentOrEmptyMap(value(native, "spec", "attachmentTickets")) || !absentOrEmptyMap(value(native, "status", "attachmentTicketStatuses")) {
		return errors.Join(err, errActualBudgetResidual)
	}
	engines, err := c.list(ctx, "engines.longhorn.io", "longhorn-system")
	if err != nil || !recoveredStorageInventory(engines, "longhorn.io/v1beta2", "Engine", "longhorn-system") {
		return errors.Join(err, errActualBudgetResidual)
	}
	for _, engine := range engines {
		if text(engine, "spec", "volumeName") == name && (text(engine, "spec", "dataEngine") != "v2" ||
			text(engine, "status", "currentState") != "stopped" || value(engine, "metadata", "deletionTimestamp") != nil) {
			return errActualBudgetResidual
		}
	}
	return nil
}
