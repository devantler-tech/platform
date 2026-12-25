package main

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Velero 1.18.4 excludes an object with this label from every backup, and everything in
// a namespace that has it. Each object has it too. Its restore path
// for one volume, a DataDownload, reads neither label nor annotation.
const (
	excludedFromBackup    = "velero.io/exclude-from-backup"
	volumesExcludedByName = "backup.velero.io/backup-volumes-excludes"
)

// The longest that a run can have objects in its namespace.
const (
	recoveryRunLimit     = 30 * time.Minute
	recoveryCleanupLimit = 10 * time.Minute
	recoveryLongest      = recoveryRunLimit + recoveryCleanupLimit + 5*time.Minute
)

// excludePodVolumes names every volume of a Pod for a backup that would take them all.
func excludePodVolumes(pod object) object {
	var names []string
	for _, volume := range items(child(pod, "spec"), "volumes") {
		names = append(names, text(volume, "name"))
	}
	child(pod, "metadata")["annotations"] = object{volumesExcludedByName: strings.Join(names, ",")}
	return pod
}

// unexcluded says that admission left an object for a backup to take.
func unexcluded(want, actual object) bool {
	m := child(actual, "metadata")
	return text(child(m, "labels"), excludedFromBackup) != "true" ||
		text(child(m, "annotations"), volumesExcludedByName) != text(child(child(want, "metadata"), "annotations"), volumesExcludedByName)
}

// noBackupOverlap refuses to start while a backup that can hold this run's namespace is
// not over, or when one of its schedules runs before the longest run would be over.
func (d *recoveryDriver) noBackupOverlap(ctx context.Context, now time.Time) error {
	d.stage = "backup-in-progress"
	backups, err := d.list(ctx, "Backup", "velero", "")
	if err != nil {
		return err
	}
	for _, backup := range backups {
		over := slices.Contains([]string{"Completed", "PartiallyFailed", "Failed", "FailedValidation", "Deleting"}, text(child(backup, "status"), "phase"))
		if !over && d.backedUpBy(child(backup, "spec")) {
			return errors.New("backup-in-progress")
		}
	}
	d.stage = "backup-scheduled"
	schedules, err := d.list(ctx, "Schedule", "velero", "")
	if err != nil || len(schedules) == 0 {
		return errors.New("backup-schedules")
	}
	for _, schedule := range schedules {
		spec := child(schedule, "spec")
		if spec["paused"] == true || !d.backedUpBy(child(spec, "template")) {
			continue
		}
		// Like the controller: a run is due at the first time after the last one, so one
		// that is overdue starts at any moment, and so does one without a known time.
		var last time.Time
		for _, stated := range []string{text(child(schedule, "metadata"), "creationTimestamp"), text(child(schedule, "status"), "lastBackup"), text(child(schedule, "status"), "lastSkipped")} {
			if at, err := time.Parse(time.RFC3339, stated); err == nil && at.After(last) {
				last = at
			}
		}
		due, err := dueBy(text(spec, "schedule"), last, now.Add(recoveryLongest))
		if err != nil || due {
			return errors.New("backup-scheduled")
		}
	}
	return nil
}

// backedUpBy checks the run's namespace and the serving mailbox for backup-only runs.
func (d *recoveryDriver) backedUpBy(spec object) bool {
	included, _ := spec["includedNamespaces"].([]any)
	return len(included) == 0 || slices.ContainsFunc(included, func(name any) bool {
		namespace, plain := name.(string)
		return !plain || strings.ContainsAny(namespace, "*?[{") || namespace == d.i.namespace ||
			(d.i.backupOnly && namespace == "private-mail")
	})
}

// dueBy says whether a cron expression matches a minute after one time and up to
// another, in UTC like the pinned controller's. What it does not understand is an error.
func dueBy(expression string, after, until time.Time) (bool, error) {
	fields := strings.Fields(expression)
	if len(fields) != 5 {
		return false, errors.New("schedule")
	}
	var sets [5]map[int]bool
	for n, bounds := range [5][2]int{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 6}} {
		set, err := cronField(fields[n], bounds[0], bounds[1])
		if err != nil {
			return false, err
		}
		sets[n] = set
	}
	// Every expression matches again within this time, or never did.
	if earliest := until.AddDate(-8, 0, -1); after.Before(earliest) {
		after = earliest
	}
	day := time.Time{}
	for at := after.UTC().Truncate(time.Minute).Add(time.Minute); !at.After(until); {
		if !day.Equal(at.Truncate(24 * time.Hour)) {
			day = at.Truncate(24 * time.Hour)
			dom, dow := sets[2][at.Day()], sets[4][int(at.Weekday())]
			matches := dom && dow
			// Cron takes either day when both are restricted.
			if !strings.HasPrefix(fields[2], "*") && !strings.HasPrefix(fields[4], "*") {
				matches = dom || dow
			}
			if !matches || !sets[3][int(at.Month())] {
				at = day.Add(24 * time.Hour)
				continue
			}
		}
		if sets[0][at.Minute()] && sets[1][at.Hour()] {
			return true, nil
		}
		at = at.Add(time.Minute)
	}
	return false, nil
}

func cronField(field string, low, high int) (map[int]bool, error) {
	set := map[int]bool{}
	for part := range strings.SplitSeq(field, ",") {
		span, rawStep, stepped := strings.Cut(part, "/")
		first, last, step := low, high, 1
		var err error
		if stepped {
			step, err = strconv.Atoi(rawStep)
		}
		if span != "*" {
			from, to, ranged := strings.Cut(span, "-")
			var wrong error
			first, wrong = strconv.Atoi(from)
			err = errors.Join(err, wrong)
			if ranged {
				last, wrong = strconv.Atoi(to)
				err = errors.Join(err, wrong)
			} else if !stepped {
				last = first
			}
		}
		if err != nil || step < 1 || first < low || last > high || first > last {
			return nil, errors.New("schedule")
		}
		for value := first; value <= last; value += step {
			set[value] = true
		}
	}
	return set, nil
}
