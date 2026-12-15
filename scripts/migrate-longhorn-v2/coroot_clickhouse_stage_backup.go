package main

import "context"

func corootClickHouseStageBackupExcluded(claim object) bool {
	return text(claim, "metadata", "labels", corootClickHouseBackupExcludeLabel) == "true"
}

// Reconcile claims created by an earlier protected attempt. This label belongs
// to the staging claim and must never be copied to the serving replacement.
func (s *corootClickHouseStage) excludeClaimFromBackup(ctx context.Context, current, desired object) (object, error) {
	id := benchmarkIdentity(current)
	if !matchesCorootClickHouseStageClaim(current, desired) || (s.record.Claim.UID != "" && id != s.record.Claim) ||
		!corootClickHouseStageBackupExcluded(desired) {
		return nil, errCorootClickHouseStage
	}
	if corootClickHouseStageBackupExcluded(current) {
		return current, nil
	}
	change := object{"op": "add", "path": "/metadata/labels/velero.io~1exclude-from-backup", "value": "true"}
	if value(current, "metadata", "labels") == nil {
		change = object{"op": "add", "path": "/metadata/labels", "value": object{corootClickHouseBackupExcludeLabel: "true"}}
	}
	if err := sourceCurrent(ctx, s.c.run, s.source); err != nil {
		return nil, err
	}
	patchErr := s.c.patch(ctx, "persistentvolumeclaim", id.Namespace, current, change)
	checked, err := s.c.get(ctx, "persistentvolumeclaim", id.Namespace, id.Name, false)
	if err != nil || benchmarkIdentity(checked) != id || !matchesCorootClickHouseStageClaim(checked, desired) ||
		text(checked, "spec", "volumeName") != text(current, "spec", "volumeName") || !corootClickHouseStageBackupExcluded(checked) {
		if patchErr != nil {
			return nil, patchErr
		}
		return nil, errCorootClickHouseStage
	}
	return checked, nil
}
