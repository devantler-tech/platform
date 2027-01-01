package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"time"
)

// The full restore rehearsal exercised 50,000 objects (platform#8733).
const restoreRehearsalObjects = 50_000

const (
	envelopeWithin  = "WITHIN"
	envelopeAbove   = "ABOVE"
	envelopeUnknown = "UNKNOWN"
)

func checkVeleroRestoreEnvelope(ctx context.Context, read readFunc, now time.Time, out io.Writer) int {
	verdict := veleroRestoreEnvelope(ctx, read, now.UTC())
	if _, err := fmt.Fprintf(out, "velero_restore_envelope=%s\n", verdict); err != nil {
		return 2
	}
	switch verdict {
	case envelopeWithin:
		return 0
	case envelopeAbove:
		return 3
	default:
		return 2
	}
}

func veleroRestoreEnvelope(ctx context.Context, read readFunc, now time.Time) string {
	backups, err := readScheduledBackups(ctx, read, now)
	if err != nil {
		return envelopeUnknown
	}
	var newest scheduledBackup
	for _, backup := range backups {
		if backup.ScheduledAt.After(newest.ScheduledAt) && eligibleRestoreBackup(backup, now) {
			newest = backup
		}
	}
	if !newest.validCompletion(now) {
		return envelopeUnknown
	}

	var progress struct {
		// Velero records the number actually written to the archive here.
		ItemsBackedUp int `json:"itemsBackedUp"`
	}
	if json.Unmarshal(newest.Status.Progress, &progress) != nil || progress.ItemsBackedUp <= 0 {
		return envelopeUnknown
	}
	if progress.ItemsBackedUp > restoreRehearsalObjects {
		return envelopeAbove
	}
	return envelopeWithin
}

func eligibleRestoreBackup(backup scheduledBackup, now time.Time) bool {
	return backup.Metadata.DeletionTimestamp == nil && backup.Status.Phase == "Completed" && backup.Status.Errors == 0 &&
		(backup.Status.Expiration == nil || backup.Status.Expiration.After(now))
}
