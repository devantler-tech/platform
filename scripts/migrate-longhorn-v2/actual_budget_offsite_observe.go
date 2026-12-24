package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
)

const (
	observeActualBudgetOffsiteOperation = "observe-actual-budget-offsite-replay"
	actualBudgetOffsiteReplayOperation  = "replay-actual-budget-offsite"
)

type actualBudgetOffsiteObservation struct {
	Claim, PV, Volume, Deployment, Serving benchmarkResource
	Archived                               actualBudgetArchivedPod
	Backup                                 rustFSBackupReceipt
	BackupExpiresAt                        string `json:",omitempty"`
	BackupSchedule                         string `json:",omitempty"`
}

func authorizeActualBudgetOffsiteObservation(getenv func(string) string) error {
	if getenv("LONGHORN_V2_OPERATION") != observeActualBudgetOffsiteOperation ||
		getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" {
		return errActualBudgetOffsiteSource
	}
	return authorizeWorkflow(getenv, observeActualBudgetOffsiteOperation)
}

func (c client) observeActualBudgetOffsiteReplay(ctx context.Context, source string) (actualBudgetOffsiteObservation, string, error) {
	var zero actualBudgetOffsiteObservation
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	if c.context != "admin@prod" || !commandContextActive(ctx) || sourceCurrent(ctx, c.run, source) != nil {
		return zero, "", errActualBudgetOffsiteSource
	}
	before, err := c.readActualBudgetOffsiteArchive(ctx)
	if err != nil {
		return zero, "", err
	}
	after, err := c.readActualBudgetOffsiteArchive(ctx)
	if err != nil || after != before || sourceCurrent(ctx, c.run, source) != nil {
		return zero, "", errors.Join(err, errActualBudgetOffsiteSource)
	}
	digest, err := keeperTemplateSHA(after)
	return after, digest, err
}

func (c client) readActualBudgetOffsiteArchive(ctx context.Context) (actualBudgetOffsiteObservation, error) {
	var zero actualBudgetOffsiteObservation
	claim, serving, err := c.readActualBudgetOffsiteStorage(ctx)
	if err != nil {
		return zero, err
	}
	deployment, err := c.get(ctx, "deployment", actualBudgetNamespace, actualBudgetDeployment, false)
	if err != nil {
		return zero, err
	}
	replicas, err := c.list(ctx, "replicasets", actualBudgetNamespace)
	if err != nil || !recoveredStorageInventory(replicas, "apps/v1", "ReplicaSet", actualBudgetNamespace) {
		return zero, errors.Join(err, errActualBudgetOffsiteSource)
	}
	transfers, err := c.list(ctx, "podvolumebackups.velero.io", "velero")
	if err != nil || !recoveredStorageInventory(transfers, "velero.io/v1", "PodVolumeBackup", "velero") {
		return zero, errors.Join(err, errActualBudgetOffsiteSource)
	}
	now := time.Now().UTC()
	location, locationSpec, err := c.readRustFSBackupLocation(ctx, now)
	if err != nil {
		return zero, err
	}
	repository, err := c.readActualBudgetOffsiteRepository(ctx)
	if err != nil {
		return zero, err
	}
	claimID := benchmarkIdentity(claim)
	var latest time.Time
	var selected object
	var ambiguous bool
	for _, transfer := range transfers {
		if text(transfer, "metadata", "labels", "velero.io/pvc-uid") != claimID.UID ||
			text(transfer, "status", "phase") != "Completed" || text(transfer, "spec", "uploaderType") != "kopia" ||
			text(transfer, "spec", "backupStorageLocation") != location.Name {
			continue
		}
		completed, err := time.Parse(time.RFC3339, text(transfer, "status", "completionTimestamp"))
		if err != nil || completed.Before(now.Add(-48*time.Hour)) || completed.After(now) || completed.Before(latest) {
			continue
		}
		if completed.Equal(latest) {
			ambiguous = true
			continue
		}
		selected, latest, ambiguous = transfer, completed, false
	}
	if selected == nil || ambiguous {
		return zero, errActualBudgetOffsiteSource
	}
	archived, err := bindActualBudgetArchivedPod(claim, deployment, selected, replicas)
	if err != nil {
		return zero, err
	}
	parent, err := c.get(ctx, "backups.velero.io", "velero", text(selected, "metadata", "labels", "velero.io/backup-name"), false)
	if err != nil {
		return zero, err
	}
	backup, err := qualifyFilesystemBackup(claimID, actualBudgetDeployment, selected, parent, repository, location, locationSpec, defaultFilesystemBackupBytes, now)
	if err != nil || !actualBudgetUniqueArchiveTransfer(transfers, parent, claimID, archived, backup) {
		return zero, errors.Join(err, errActualBudgetOffsiteSource)
	}
	serving.Deployment, serving.Archived, serving.Backup = benchmarkIdentity(deployment), archived, backup
	serving.BackupExpiresAt = text(parent, "status", "expiration")
	serving.BackupSchedule = text(parent, "metadata", "labels", "velero.io/schedule-name")
	return serving, nil
}

func (c client) readActualBudgetOffsiteStorage(ctx context.Context) (object, actualBudgetOffsiteObservation, error) {
	var zero actualBudgetOffsiteObservation
	claim, err := c.get(ctx, "persistentvolumeclaim", actualBudgetNamespace, actualBudgetV2Claim, false)
	if err != nil || !recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", actualBudgetNamespace) ||
		text(claim, "metadata", "name") != actualBudgetV2Claim || text(claim, "status", "phase") != "Bound" ||
		text(claim, "spec", "storageClassName") != "longhorn-v2" || !providerRWOFilesystem(claim) {
		return nil, zero, errors.Join(err, errActualBudgetOffsiteSource)
	}
	name := text(claim, "spec", "volumeName")
	if !benchmarkDynamicVolume.MatchString(name) {
		return nil, zero, errActualBudgetOffsiteSource
	}
	pv, err := c.get(ctx, "persistentvolume", "", name, false)
	if err != nil || text(pv, "status", "phase") != "Bound" ||
		!retainedPVBinding(pv, benchmarkIdentity(pv), benchmarkIdentity(claim), actualBudgetNamespace, "longhorn-v2", "driver.longhorn.io", name) {
		return nil, zero, errors.Join(err, errActualBudgetOffsiteSource)
	}
	volume, err := c.get(ctx, "volumes.longhorn.io", "longhorn-system", name, false)
	if err != nil || !recoveredNativeObject(volume, "longhorn.io/v1beta2", "Volume", "longhorn-system") ||
		text(volume, "metadata", "name") != name || text(volume, "spec", "dataEngine") != "v2" ||
		text(volume, "status", "state") != "attached" || text(volume, "status", "robustness") != "healthy" ||
		value(volume, "spec", "numberOfReplicas") != float64(3) || text(volume, "status", "currentNodeID") == "" {
		return nil, zero, errors.Join(err, errActualBudgetOffsiteSource)
	}
	pods, err := c.list(ctx, "pods", actualBudgetNamespace)
	if err != nil || !recoveredStorageInventory(pods, "v1", "Pod", actualBudgetNamespace) {
		return nil, zero, errors.Join(err, errActualBudgetOffsiteSource)
	}
	var serving benchmarkResource
	for _, pod := range pods {
		if !podReferencesClaim(pod, actualBudgetV2Claim) {
			continue
		}
		if serving != (benchmarkResource{}) || !ready(valueObject(pod, "status")) ||
			!actualBudgetArchiveTemplate(pod) || text(pod, "spec", "nodeName") != text(volume, "status", "currentNodeID") {
			return nil, zero, errActualBudgetOffsiteSource
		}
		serving = benchmarkIdentity(pod)
	}
	if serving == (benchmarkResource{}) {
		return nil, zero, errActualBudgetOffsiteSource
	}
	return claim, actualBudgetOffsiteObservation{
		Claim: benchmarkIdentity(claim), PV: benchmarkIdentity(pv), Volume: benchmarkIdentity(volume), Serving: serving,
	}, nil
}

func (c client) readActualBudgetOffsiteRepository(ctx context.Context) (object, error) {
	repositories, err := c.list(ctx, "backuprepositories.velero.io", "velero")
	if err != nil || !recoveredStorageInventory(repositories, "velero.io/v1", "BackupRepository", "velero") {
		return nil, errors.Join(err, errActualBudgetOffsiteSource)
	}
	var repo object
	for _, candidate := range repositories {
		if text(candidate, "spec", "volumeNamespace") != actualBudgetNamespace ||
			text(candidate, "spec", "backupStorageLocation") != "default" || text(candidate, "spec", "repositoryType") != "kopia" {
			continue
		}
		if repo != nil || !readyFilesystemBackupRepository(candidate, actualBudgetNamespace) {
			return nil, errActualBudgetOffsiteSource
		}
		repo = candidate
	}
	if repo == nil {
		return nil, errActualBudgetOffsiteSource
	}
	return repo, nil
}

func actualBudgetUniqueArchiveTransfer(transfers []object, parent object, claim benchmarkResource, archived actualBudgetArchivedPod, backup rustFSBackupReceipt) bool {
	matches := 0
	for _, transfer := range transfers {
		labels := valueObject(transfer, "metadata", "labels")
		exact := benchmarkIdentity(transfer) == backup.Transfer
		owned := controlledBy(transfer, parent)
		if !exact && !owned && text(labels, "velero.io/backup-uid") != backup.Parent.UID &&
			text(labels, "velero.io/backup-name") != backup.Parent.Name {
			continue
		}
		pod := valueObject(transfer, "spec", "pod")
		sameSelector := text(pod, "namespace") == actualBudgetNamespace &&
			strings.HasPrefix(text(pod, "name"), archived.ReplicaSet.Name+"-")
		if !exact && !sameSelector && text(pod, "uid") != archived.Pod.UID && text(labels, "velero.io/pvc-uid") != claim.UID {
			continue
		}
		if !exact || !owned || !rustFSReplayTransferMatches(transfer, archived.Pod, claim, backup) {
			return false
		}
		matches++
	}
	return matches == 1
}

func actualBudgetOffsiteReadCommand(ctx context.Context, input []byte, program string, args ...string) ([]byte, error) {
	if input != nil || !actualBudgetOffsiteReadAllowed(program, args...) || !commandContextActive(ctx) {
		return nil, errActualBudgetOffsiteSource
	}
	return inventoryExecuteCommand(ctx, program, args...)
}

func actualBudgetOffsiteReadAllowed(program string, args ...string) bool {
	if program == "git" {
		return inventoryReadAllowed(program, args...)
	}
	if program != "kubectl" || len(args) < 5 ||
		!slices.Equal(args[:3], []string{"--context=admin@prod", "--request-timeout=20s", "get"}) {
		return false
	}
	const namespace = "--namespace=" + actualBudgetNamespace
	tail := args[4:]
	switch args[3] {
	case "persistentvolumeclaim":
		return slices.Equal(tail, []string{actualBudgetV2Claim, "--output=json", namespace})
	case "deployment":
		return slices.Equal(tail, []string{actualBudgetDeployment, "--output=json", namespace})
	case "pods", "replicasets":
		return slices.Equal(tail, []string{"--output=json", namespace})
	case "persistentvolume":
		return benchmarkDynamicVolume.MatchString(tail[0]) && slices.Equal(tail[1:], []string{"--output=json"})
	case "volumes.longhorn.io":
		return benchmarkDynamicVolume.MatchString(tail[0]) && slices.Equal(tail[1:], []string{"--output=json", "--namespace=longhorn-system"})
	case "backupstoragelocations.velero.io":
		return slices.Equal(tail, []string{"default", "--output=json", "--namespace=velero"})
	case "backuprepositories.velero.io", "podvolumebackups.velero.io":
		return slices.Equal(tail, []string{"--output=json", "--namespace=velero"})
	case "backups.velero.io":
		return kubeName.MatchString(tail[0]) && slices.Equal(tail[1:], []string{"--output=json", "--namespace=velero"})
	}
	return false
}
