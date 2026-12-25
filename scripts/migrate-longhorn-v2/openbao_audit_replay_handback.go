package main

import "context"

func (j *openBaoAuditReplayJournal) returnAuditOriginal(ctx context.Context, c client, plan openBaoAuditReplayPlan) error {
	if !j.record.OriginalRebind || j.record.OriginalReturned || j.record.Evidence != plan.Source || j.record.Assets["provider-attachment"].UID == "" {
		return errOpenBaoAuditArchive
	}
	if err := returnOpenBaoAuditOriginal(ctx, c, j.record, j.record.Source); err != nil {
		return err
	}
	next := j.record
	next.OriginalReturned = true
	return j.save(ctx, c, next)
}
