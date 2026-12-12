package main

import (
	"context"
	"strconv"
)

func openBaoAuditRestoredClaimMatches(claim, desired object, snapshot openBaoAuditSnapshot) bool {
	id := benchmarkIdentity(claim)
	size := text(desired, "spec", "resources", "requests", "storage")
	owner := text(desired, "metadata", "labels", openBaoAuditRestoreOwner)
	return validCanonicalRunID(owner) && recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", openBaoAuditRestoreNamespacePrefix+owner) &&
		id.Name == openBaoAuditRestoreClaim && nativeRestoreUID(id.UID) && id.UID != snapshot.Claim.UID &&
		text(claim, "metadata", "labels", openBaoAuditRestoreOwner) == owner &&
		text(claim, "metadata", "labels", "velero.io/exclude-from-backup") == "true" &&
		text(claim, "spec", "storageClassName") == "longhorn-v2" && providerRWOFilesystem(claim) &&
		value(claim, "spec", "dataSource") == nil && value(claim, "spec", "dataSourceRef") == nil &&
		text(claim, "spec", "volumeName") == "pvc-"+id.UID && size != "" &&
		text(claim, "spec", "resources", "requests", "storage") == size &&
		text(claim, "status", "phase") == "Bound" && text(claim, "status", "capacity", "storage") == size
}

func readOpenBaoAuditRestoredStorage(ctx context.Context, c client, claim, desired object, snapshot openBaoAuditSnapshot, node string,
	disks []cnpgRecoveryDiskBinding) (benchmarkResource, benchmarkResource, error) {
	if !openBaoAuditRestoredClaimMatches(claim, desired, snapshot) {
		return benchmarkResource{}, benchmarkResource{}, errOpenBaoAuditArchive
	}
	gib := (snapshot.Bytes+recoveryGiB-1)/recoveryGiB + 2
	size := text(desired, "spec", "resources", "requests", "storage")
	if snapshot.Bytes == 0 || snapshot.Bytes > 40*recoveryGiB || size != strconv.FormatUint(gib, 10)+"Gi" {
		return benchmarkResource{}, benchmarkResource{}, errOpenBaoAuditArchive
	}
	bytes := strconv.FormatUint(gib*recoveryGiB, 10)
	return readQualifiedV2Attachment(ctx, c, claim, node, benchmarkIdentity(claim).Namespace, size, bytes, disks, errOpenBaoAuditArchive)
}
