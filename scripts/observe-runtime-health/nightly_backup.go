package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

const (
	nightlySchedule     = "velero-daily-full"
	nightlyLabel        = "velero.io/schedule-name"
	veleroAPI           = "/apis/velero.io/v1/namespaces/velero"
	nightlySchedulePath = veleroAPI + "/schedules/" + nightlySchedule
	nightlyBackupsPath  = veleroAPI + "/backups?labelSelector=" + nightlyLabel + "%3D" + nightlySchedule
	backupNameTime      = "20060102150405"
	backupCompleted     = "COMPLETED"
)

type scheduledBackup struct {
	ScheduledAt time.Time `json:"-"`
	Metadata    struct {
		Name              string            `json:"name"`
		Labels            map[string]string `json:"labels"`
		DeletionTimestamp *time.Time        `json:"deletionTimestamp"`
	} `json:"metadata"`
	Status struct {
		Phase      string          `json:"phase"`
		Errors     int             `json:"errors"`
		Completed  *time.Time      `json:"completionTimestamp"`
		Expiration *time.Time      `json:"expiration"`
		Progress   json.RawMessage `json:"progress"`
	} `json:"status"`
}

func checkNightlyBackup(ctx context.Context, read readFunc, now time.Time, out io.Writer) bool {
	status := nightlyBackupStatus(ctx, read, now)
	_, err := fmt.Fprintf(out, "nightly_backup_status=%s\n", status)
	return err == nil && status == backupCompleted
}

func nightlyBackupSlot(ctx context.Context, read readFunc, now time.Time) time.Time {
	body, err := read(ctx, nightlySchedulePath)
	if err != nil {
		return time.Time{}
	}
	var schedule struct {
		Spec struct {
			Cron   string `json:"schedule"`
			Paused bool   `json:"paused"`
		} `json:"spec"`
	}
	if json.Unmarshal(body, &schedule) != nil || schedule.Spec.Paused {
		return time.Time{}
	}

	// Production uses one fixed daily slot in UTC.
	fields := strings.Fields(schedule.Spec.Cron)
	if len(fields) != 5 || fields[2] != "*" || fields[3] != "*" || fields[4] != "*" {
		return time.Time{}
	}
	minute, minErr := strconv.Atoi(fields[0])
	hour, hourErr := strconv.Atoi(fields[1])
	if minErr != nil || hourErr != nil || minute < 0 || minute > 59 || hour < 0 || hour > 23 {
		return time.Time{}
	}
	slot := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, time.UTC)
	if now.Before(slot) {
		return slot.AddDate(0, 0, -1)
	}
	return slot
}

func readScheduledBackups(ctx context.Context, read readFunc, now time.Time) ([]scheduledBackup, error) {
	body, err := read(ctx, nightlyBackupsPath)
	if err != nil {
		return nil, errEvidence
	}
	var list struct {
		Metadata struct {
			Continue string `json:"continue"`
		} `json:"metadata"`
		Items []scheduledBackup `json:"items"`
	}
	if json.Unmarshal(body, &list) != nil || list.Items == nil || list.Metadata.Continue != "" {
		return nil, errEvidence
	}

	scheduled := make([]scheduledBackup, 0, len(list.Items))
	for _, backup := range list.Items {
		if backup.Metadata.Labels[nightlyLabel] != nightlySchedule {
			return nil, errEvidence
		}
		nameTime, named := strings.CutPrefix(backup.Metadata.Name, nightlySchedule+"-")
		if !named {
			// A manually named backup from the same template is not the scheduled job.
			continue
		}
		created, err := time.Parse(backupNameTime, nameTime)
		if err != nil || created.After(now) {
			return nil, errEvidence
		}
		// Velero creates Backup objects again when syncing from the bucket, so
		// the Kubernetes creation timestamp cannot order chronological runs.
		backup.ScheduledAt = created
		scheduled = append(scheduled, backup)
	}
	return scheduled, nil
}

func nightlyBackupStatus(ctx context.Context, read readFunc, now time.Time) string {
	now = now.UTC()
	slot := nightlyBackupSlot(ctx, read, now)
	if slot.IsZero() {
		return "UNKNOWN"
	}
	backups, err := readScheduledBackups(ctx, read, now)
	if err != nil {
		return "UNKNOWN"
	}

	var newest scheduledBackup
	for _, backup := range backups {
		if backup.ScheduledAt.After(newest.ScheduledAt) {
			newest = backup
		}
	}

	if newest.ScheduledAt.Before(slot) {
		return "MISSING"
	}
	if newest.Metadata.DeletionTimestamp != nil || newest.Status.Phase != "Completed" || newest.Status.Errors != 0 {
		return "INCOMPLETE"
	}
	if !newest.validCompletion(now) {
		return "UNKNOWN"
	}
	if newest.Status.Expiration != nil && !newest.Status.Expiration.After(now) {
		return "INCOMPLETE"
	}
	return backupCompleted
}

func (backup scheduledBackup) validCompletion(now time.Time) bool {
	return backup.Status.Completed != nil && !backup.Status.Completed.Before(backup.ScheduledAt) && !backup.Status.Completed.After(now)
}
