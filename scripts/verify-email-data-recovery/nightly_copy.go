package main

import (
	"context"
	"errors"
	"time"
)

const nightlySchedule = "velero-daily-full"

// scheduledBackups is the identity of every backup that the nightly schedule made. A
// backup that a person or a proof asked for says nothing about the nightly one.
func (d *recoveryDriver) scheduledBackups(ctx context.Context) (map[string]bool, error) {
	backups, err := d.list(ctx, "Backup", "velero", "velero.io/schedule-name="+nightlySchedule)
	if err != nil {
		return nil, errors.New("backup-schedule")
	}
	scheduled := map[string]bool{}
	for _, backup := range backups {
		meta := child(backup, "metadata")
		if uid := text(meta, "uid"); uid != "" && text(child(meta, "labels"), "velero.io/schedule-name") == nightlySchedule {
			scheduled[uid] = true
		}
	}
	return scheduled, nil
}

// readNightlyCopy restores the newest backup that the normal schedule made, opens that
// copy with the server that production runs, and reads the company mailbox from it. It
// signs in to no serving account, so it can show that the copy is whole and readable,
// but not that it equals the serving store.
func (d *recoveryDriver) readNightlyCopy(ctx context.Context, report *rehearsalReport, preflight func(context.Context) (string, error)) error {
	started := time.Now()
	if _, err := preflight(ctx); err != nil {
		return err
	}
	d.stage = "backup-selection"
	snapshot, age, err := d.newestBackup(ctx)
	if err != nil {
		return err
	}
	report.add("backup_age_minutes", int(age.Minutes()))
	reader, admin, err := d.restore(ctx, snapshot)
	if err != nil {
		return err
	}
	report.seconds("restore", started)
	report.result = "FAILED"
	d.stage = "reader"
	if err = d.isolated(ctx); err != nil {
		return err
	}
	endpoint, stop, err := d.openReader(ctx, "reader", reader.uid)
	if err != nil {
		return err
	}
	defer stop()
	person, _, err := copyClients(endpoint, admin)
	if err != nil {
		return err
	}
	d.stage = "reader-session"
	if err = person.session(ctx); err != nil {
		return err
	}
	contents, err := d.takeContents(ctx, "reader", person)
	if err != nil {
		return err
	}
	census, err := d.takeCensus(ctx, "reader", person)
	if err != nil {
		return err
	}
	// Two different reads of the store must agree on what it holds.
	d.stage = "reader-census-comparison"
	if census.mailboxes == 0 || census.messages != len(contents) {
		return errors.New("reader-census")
	}
	d.stage = "reader"
	if err = d.isolated(ctx); err != nil {
		return err
	}
	report.seconds("total", started)
	return nil
}
