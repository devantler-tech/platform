package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestNightlyBackupCheck(t *testing.T) {
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	yesterday := backupForTest("20261227021700", "Completed", 0, "2026-12-27T06:00:00Z")
	complete := backupForTest("20261228021700", "Completed", 0, "2026-12-28T06:00:00Z")
	running := backupForTest("20261228021800", "InProgress", 0, "")
	failed := backupForTest("20261228021800", "Failed", 1, "")
	partial := backupForTest("20261228021800", "PartiallyFailed", 1, "")
	badName := backupForTest("not-a-date", "New", 0, "")
	future := backupForTest("20261229021700", "New", 0, "")
	noCompletion := backupForTest("20261228021800", "Completed", 0, "")
	withErrors := backupForTest("20261228021800", "Completed", 1, "2026-12-28T06:00:00Z")

	for _, tc := range []struct {
		name string
		at   time.Time
		body string
		want string
	}{
		{"newest completed", now, backupList(complete, yesterday), "COMPLETED"},
		{"before today's slot", now.Add(-8 * time.Hour), backupList(yesterday), "COMPLETED"},
		{"at today's slot old result is stale", now.Add(-7*time.Hour - 43*time.Minute), backupList(yesterday), "MISSING"},
		{"missing", now, backupList(), "MISSING"},
		{"newer running", now, backupList(complete, running), "INCOMPLETE"},
		{"newer failed in reverse order", now, backupList(failed, complete), "INCOMPLETE"},
		{"newer partially failed", now, backupList(complete, partial), "INCOMPLETE"},
		{"completed with errors", now, backupList(complete, withErrors), "INCOMPLETE"},
		{"completed without a completion time", now, backupList(complete, noCompletion), "UNKNOWN"},
		{"invalid backup timestamp", now, backupList(complete, badName), "UNKNOWN"},
		{"future backup timestamp", now, backupList(complete, future), "UNKNOWN"},
		{"partial list", now, `{"metadata":{"continue":"next"},"items":[` + complete + `]}`, "UNKNOWN"},
		{"unreadable list", now, `{"items":null}`, "UNKNOWN"},
		{"read failure", now, "", "UNKNOWN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := func(_ context.Context, path string) ([]byte, error) {
				if path == "/apis/velero.io/v1/namespaces/velero/schedules/velero-daily-full" {
					return []byte(`{"spec":{"schedule":"17 2 * * *"}}`), nil
				}
				if path != "/apis/velero.io/v1/namespaces/velero/backups?labelSelector=velero.io/schedule-name%3Dvelero-daily-full" {
					t.Fatalf("unexpected API target %q", path)
				}
				if tc.body == "" {
					return nil, errEvidence
				}
				return []byte(tc.body), nil
			}
			var out strings.Builder
			ok := checkNightlyBackup(context.Background(), read, tc.at, &out)
			if wantOK := tc.want == "COMPLETED"; ok != wantOK {
				t.Fatalf("nightly backup check succeeded = %v, want %v", ok, wantOK)
			}
			if wantOutput := "nightly_backup_status=" + tc.want + "\n"; out.String() != wantOutput {
				t.Fatalf("nightly backup output = %q, want %q", out.String(), wantOutput)
			}
		})
	}
}

func backupForTest(nameTime, phase string, errors int, completed string) string {
	completion := "null"
	if completed != "" {
		completion = fmt.Sprintf("%q", completed)
	}
	return fmt.Sprintf(`{"metadata":{"name":"velero-daily-full-%s","labels":{"velero.io/schedule-name":"velero-daily-full"}},"status":{"phase":%q,"errors":%d,"completionTimestamp":%s}}`, nameTime, phase, errors, completion)
}

func backupList(items ...string) string {
	return fmt.Sprintf(`{"items":[%s]}`, strings.Join(items, ","))
}

func TestNightlyBackupSchedule(t *testing.T) {
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, schedule string
		want           string
	}{
		{"moved to a later slot", `{"spec":{"schedule":"17 11 * * *"}}`, "COMPLETED"},
		{"paused", `{"spec":{"schedule":"17 2 * * *","paused":true}}`, "UNKNOWN"},
		{"non-daily", `{"spec":{"schedule":"17 2 * * 1"}}`, "UNKNOWN"},
		{"missing", `{}`, "UNKNOWN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := func(_ context.Context, path string) ([]byte, error) {
				if path == nightlySchedulePath {
					return []byte(tc.schedule), nil
				}
				if tc.want == "UNKNOWN" {
					t.Fatal("looked up backups without a known schedule")
				}
				previous := backupForTest("20261227111700", "Completed", 0, "2026-12-27T15:00:00Z")
				return []byte(backupList(previous)), nil
			}
			if got := nightlyBackupStatus(context.Background(), read, now); got != tc.want {
				t.Fatalf("nightly backup status = %s, want %s", got, tc.want)
			}
		})
	}
}
