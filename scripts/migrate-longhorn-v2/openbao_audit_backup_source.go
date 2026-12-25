package main

import (
	"context"
	"time"
)

const openBaoAuditPodLabel = "statefulset.kubernetes.io/pod-name"

type openBaoAuditBackupSource struct {
	Audit                              openBaoAuditSource
	Pod, Controller, RaftClaim, RaftPV benchmarkResource
}

func (c client) readOpenBaoAuditBackupLocation(ctx context.Context) (benchmarkResource, string, error) {
	location, err := c.get(ctx, "backupstoragelocations.velero.io", "velero", "default", false)
	if err != nil {
		return benchmarkResource{}, "", err
	}
	// Velero health updates also advance generation. Bind the available
	// destination by its identity and full spec instead.
	return verifySeedBackupLocation(location, time.Now())
}

func openBaoAuditBackupPodMatches(pod, sts object, member string) bool {
	if text(pod, "metadata", "name") != member || text(pod, "metadata", "labels", openBaoAuditPodLabel) != member ||
		!openBaoRunningStorageMember(pod, sts) ||
		!openBaoExactStorageMount(pod, "audit") || !openBaoExactStorageMount(pod, "data") {
		return false
	}
	expected := map[string]string{"audit": "audit-" + member, "data": "data-" + member}
	volumes, _ := value(pod, "spec", "volumes").([]any)
	for _, raw := range volumes {
		volume, ok := raw.(map[string]any)
		if !ok || len(volume) != 2 || text(volume, "name") == "" {
			return false
		}
		if value(volume, "persistentVolumeClaim") == nil {
			if value(volume, "emptyDir") == nil && value(volume, "configMap") == nil &&
				value(volume, "secret") == nil && value(volume, "projected") == nil {
				return false
			}
			continue
		}
		name := text(volume, "name")
		if expected[name] == "" || text(volume, "persistentVolumeClaim", "claimName") != expected[name] {
			return false
		}
		delete(expected, name)
	}
	return len(expected) == 0
}

func (c client) readOpenBaoAuditBackupSource(ctx context.Context, member string) (openBaoAuditBackupSource, error) {
	var zero openBaoAuditBackupSource
	const namespace = "openbao"
	audit, err := c.readOpenBaoAuditSource(ctx, member)
	if err != nil {
		return zero, err
	}
	auditPV, err := c.get(ctx, "persistentvolume", "", audit.PV.Name, false)
	if err != nil || benchmarkIdentity(auditPV) != audit.PV ||
		text(auditPV, "spec", "capacity", "storage") != "40Gi" || text(auditPV, "spec", "volumeMode") != "Filesystem" {
		return zero, errOpenBaoAuditArchive
	}
	sts, err := c.get(ctx, "statefulset", namespace, "openbao", false)
	if err != nil || !recoveredNativeObject(sts, "apps/v1", "StatefulSet", namespace) {
		return zero, errOpenBaoAuditArchive
	}
	pods, err := c.list(ctx, "pod", namespace)
	if err != nil || !recoveredStorageInventory(pods, "v1", "Pod", namespace) {
		return zero, errOpenBaoAuditArchive
	}
	var selected benchmarkResource
	for _, pod := range pods {
		if text(pod, "metadata", "labels", openBaoAuditPodLabel) != member {
			continue
		}
		if selected.UID != "" || !openBaoAuditBackupPodMatches(pod, sts, member) {
			return zero, errOpenBaoAuditArchive
		}
		selected = benchmarkIdentity(pod)
	}
	if selected.UID == "" {
		return zero, errOpenBaoAuditArchive
	}
	raftName := "data-" + member
	raft, err := c.get(ctx, "persistentvolumeclaim", namespace, raftName, false)
	if err != nil || !recoveredNativeObject(raft, "v1", "PersistentVolumeClaim", namespace) ||
		text(raft, "metadata", "name") != raftName || text(raft, "status", "phase") != "Bound" ||
		text(raft, "spec", "storageClassName") != "longhorn-v2" || text(raft, "spec", "resources", "requests", "storage") != "10Gi" {
		return zero, errOpenBaoAuditArchive
	}
	raftPV, err := c.get(ctx, "persistentvolume", "", text(raft, "spec", "volumeName"), false)
	if err != nil || !recoveredNativeObject(raftPV, "v1", "PersistentVolume", "") ||
		text(raftPV, "metadata", "name") != text(raft, "spec", "volumeName") ||
		text(raftPV, "spec", "claimRef", "uid") != text(raft, "metadata", "uid") ||
		text(raftPV, "spec", "claimRef", "namespace") != namespace || text(raftPV, "spec", "claimRef", "name") != raftName ||
		text(raftPV, "status", "phase") != "Bound" || text(raftPV, "spec", "capacity", "storage") != "10Gi" ||
		text(raftPV, "spec", "storageClassName") != "longhorn-v2" || text(raftPV, "spec", "csi", "driver") != "driver.longhorn.io" {
		return zero, errOpenBaoAuditArchive
	}
	return openBaoAuditBackupSource{Audit: audit, Pod: selected, Controller: benchmarkIdentity(sts),
		RaftClaim: benchmarkIdentity(raft), RaftPV: benchmarkIdentity(raftPV)}, nil
}
