package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"
)

const observeOpenBaoAuditArchiveOperation = "observe-openbao-audit-archive"

type openBaoAuditSource struct {
	Claim, PV, Volume benchmarkResource
}

type openBaoAuditArchiveEvidence struct {
	Source   openBaoAuditSource
	Snapshot openBaoAuditSnapshot
}

func authorizeOpenBaoAuditArchiveObservation(getenv func(string) string) error {
	if getenv("LONGHORN_V2_OPERATION") != observeOpenBaoAuditArchiveOperation ||
		getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" {
		return errOpenBaoAuditArchive
	}
	return authorizeWorkflow(getenv, observeOpenBaoAuditArchiveOperation)
}

func (c client) readOpenBaoAuditSource(ctx context.Context, member string) (openBaoAuditSource, error) {
	var zero openBaoAuditSource
	const namespace = "openbao"
	name := "audit-" + member
	claim, err := c.get(ctx, "persistentvolumeclaim", namespace, name, false)
	if err != nil || !recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", namespace) || text(claim, "metadata", "name") != name ||
		text(claim, "status", "phase") != "Bound" || text(claim, "spec", "storageClassName") != "longhorn-v2" ||
		text(claim, "spec", "resources", "requests", "storage") != "40Gi" {
		return zero, errOpenBaoAuditArchive
	}
	pvName := text(claim, "spec", "volumeName")
	pv, err := c.get(ctx, "persistentvolume", "", pvName, false)
	if err != nil || !recoveredNativeObject(pv, "v1", "PersistentVolume", "") || text(pv, "metadata", "name") != pvName ||
		text(pv, "status", "phase") != "Bound" || text(pv, "spec", "storageClassName") != "longhorn-v2" ||
		text(pv, "spec", "persistentVolumeReclaimPolicy") != "Retain" || text(pv, "spec", "csi", "driver") != "driver.longhorn.io" ||
		text(pv, "spec", "claimRef", "namespace") != namespace || text(pv, "spec", "claimRef", "name") != name ||
		text(pv, "spec", "claimRef", "uid") != text(claim, "metadata", "uid") {
		return zero, errOpenBaoAuditArchive
	}
	volumeName := text(pv, "spec", "csi", "volumeHandle")
	volume, err := c.get(ctx, "volumes.longhorn.io", "longhorn-system", volumeName, false)
	if err != nil || !recoveredNativeObject(volume, "longhorn.io/v1beta2", "Volume", "longhorn-system") ||
		text(volume, "metadata", "name") != volumeName || text(volume, "spec", "dataEngine") != "v2" ||
		text(volume, "status", "state") != "attached" || text(volume, "status", "robustness") != "healthy" ||
		text(volume, "status", "kubernetesStatus", "namespace") != namespace || text(volume, "status", "kubernetesStatus", "pvcName") != name ||
		text(volume, "status", "kubernetesStatus", "pvName") != pvName {
		return zero, errOpenBaoAuditArchive
	}
	return openBaoAuditSource{Claim: benchmarkIdentity(claim), PV: benchmarkIdentity(pv), Volume: benchmarkIdentity(volume)}, nil
}

func observeOpenBaoAuditArchives(ctx context.Context, c client, source string, now time.Time) ([]openBaoAuditArchiveEvidence, error) {
	if c.context != "admin@prod" || sourceCurrent(ctx, c.run, source) != nil {
		return nil, errOpenBaoAuditArchive
	}
	members := []string{"openbao-0", "openbao-1", "openbao-2"}
	evidence := make([]openBaoAuditArchiveEvidence, len(members))
	for i, member := range members {
		current, err := c.readOpenBaoAuditSource(ctx, member)
		if err != nil {
			return nil, err
		}
		evidence[i].Source = current
	}
	location, err := c.get(ctx, "backupstoragelocations.velero.io", "velero", "default", false)
	generation, hasGeneration := nativeObservationUint(value(location, "metadata", "generation"))
	if err != nil || !seedVeleroIdentity(location) || !hasGeneration || generation == 0 || text(location, "status", "phase") != "Available" {
		return nil, errOpenBaoAuditArchive
	}
	parents, err := c.list(ctx, "backups.velero.io", "velero")
	if err != nil || !recoveredStorageInventory(parents, "velero.io/v1", "Backup", "velero") {
		return nil, errOpenBaoAuditArchive
	}
	transfers, err := c.list(ctx, "podvolumebackups.velero.io", "velero")
	if err != nil || !recoveredStorageInventory(transfers, "velero.io/v1", "PodVolumeBackup", "velero") {
		return nil, errOpenBaoAuditArchive
	}
	for i, member := range members {
		archive, err := newestOpenBaoAuditSnapshot(evidence[i].Source.Claim, member, parents, transfers, now)
		if err != nil {
			return nil, err
		}
		current, err := c.readOpenBaoAuditSource(ctx, member)
		if err != nil || current != evidence[i].Source {
			return nil, errOpenBaoAuditArchive
		}
		evidence[i].Snapshot = archive
	}
	currentLocation, err := c.get(ctx, "backupstoragelocations.velero.io", "velero", "default", false)
	currentGeneration, hasCurrentGeneration := nativeObservationUint(value(currentLocation, "metadata", "generation"))
	if err != nil || !seedVeleroIdentity(currentLocation) || benchmarkIdentity(currentLocation) != benchmarkIdentity(location) ||
		!hasCurrentGeneration || currentGeneration != generation ||
		text(currentLocation, "status", "phase") != "Available" || sourceCurrent(ctx, c.run, source) != nil {
		return nil, errOpenBaoAuditArchive
	}
	return evidence, nil
}

func newestOpenBaoAuditSnapshot(claim benchmarkResource, member string, parents, transfers []object, now time.Time) (openBaoAuditSnapshot, error) {
	var picked openBaoAuditSnapshot
	for _, parent := range parents {
		candidate, err := selectOpenBaoAuditSnapshot(claim, member, parent, transfers, now)
		if err != nil {
			continue
		}
		if picked.ParentPhase == candidate.ParentPhase && picked.Completed.Equal(candidate.Completed) && picked != candidate {
			return openBaoAuditSnapshot{}, errOpenBaoAuditArchive
		}
		if picked.Snapshot == "" || (candidate.ParentPhase == "Completed" && picked.ParentPhase != "Completed") ||
			(picked.ParentPhase == candidate.ParentPhase && candidate.Completed.After(picked.Completed)) {
			picked = candidate
		}
	}
	if picked.Snapshot == "" {
		return openBaoAuditSnapshot{}, errOpenBaoAuditArchive
	}
	return picked, nil
}

func dispatchOpenBaoAuditArchiveObservation(ctx context.Context, c client, source string) error {
	evidence, err := observeOpenBaoAuditArchives(ctx, c, source, time.Now())
	if err != nil {
		return err
	}
	data, err := json.Marshal(evidence)
	if err != nil {
		return errOpenBaoAuditArchive
	}
	count := 0
	for _, member := range evidence {
		if member.Snapshot.ParentPhase == "Completed" {
			count++
		}
	}
	fmt.Printf("OPENBAO_AUDIT_ARCHIVE=OBSERVED members=%d completeParents=%d replay=PENDING writes=0 confirmation=%x\n", len(evidence), count, sha256.Sum256(data))
	return nil
}
