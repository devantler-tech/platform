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

func TestVeleroRestoreEnvelope(t *testing.T) {
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	previous := backupWithProgress(backupForTest("20261227021700", "Completed", 0, "2026-12-28T07:00:00Z"), `{"itemsBackedUp":49999}`)
	previous = strings.Replace(previous, `"metadata":{`, `"metadata":{"creationTimestamp":"2026-12-28T09:30:00Z",`, 1)
	latest := backupForTest("20261228021700", "Completed", 0, "2026-12-28T06:00:00Z")
	latest = strings.Replace(latest, `"metadata":{`, `"metadata":{"creationTimestamp":"2026-12-28T02:17:00Z",`, 1)
	within := backupWithProgress(latest, `{"totalItems":75000,"itemsBackedUp":50000}`)
	above := backupWithProgress(latest, `{"itemsBackedUp":50001}`)
	newer := backupWithProgress(backupForTest("20261228021800", "Completed", 0, "2026-12-28T06:30:00Z"), `{"itemsBackedUp":50001}`)
	running := strings.Replace(newer, `"phase":"Completed"`, `"phase":"InProgress"`, 1)
	failed := strings.Replace(newer, `"phase":"Completed"`, `"phase":"Failed"`, 1)
	withErrors := strings.Replace(newer, `"errors":0`, `"errors":1`, 1)
	manual := strings.Replace(newer, `"name":"velero-daily-full-20261228021800"`, `"name":"manual-backup"`, 1)
	deleting := strings.Replace(newer, `"metadata":{`, `"metadata":{"deletionTimestamp":"2026-12-28T08:00:00Z",`, 1)
	expired := strings.Replace(newer, `"status":{`, `"status":{"expiration":"2026-12-28T10:00:00Z",`, 1)
	invalidExpiration := strings.Replace(newer, `"status":{`, `"status":{"expiration":"invalid-date",`, 1)
	missingCompletion := strings.Replace(within, `,"completionTimestamp":"2026-12-28T06:00:00Z"`, "", 1)
	invalidCompletion := strings.Replace(within, "2026-12-28T06:00:00Z", "invalid-date", 1)
	earlyCompletion := strings.Replace(within, "2026-12-28T06:00:00Z", "2026-12-28T02:16:59Z", 1)
	futureCompletion := strings.Replace(within, "2026-12-28T06:00:00Z", "2026-12-28T10:00:01Z", 1)
	invalidName := strings.Replace(within, "20261228021700", "20261232021700", 1)

	for _, tc := range []struct {
		name, body, envelope string
		code                 int
	}{
		{"at the limit", backupList(within), "WITHIN", 0},
		{"select by scheduled name over completion or creation order", backupList(above, previous), "ABOVE", 3},
		{"select by scheduled name in the opposite list order", backupList(previous, above), "ABOVE", 3},
		{"newer running", backupList(previous, running), "WITHIN", 0},
		{"newer failed", backupList(previous, failed), "WITHIN", 0},
		{"newer completed with errors", backupList(previous, withErrors), "WITHIN", 0},
		{"manual backup with the schedule label", backupList(previous, manual), "WITHIN", 0},
		{"newer deleting", backupList(previous, deleting), "WITHIN", 0},
		{"newer expired", backupList(previous, expired), "WITHIN", 0},
		{"invalid expiration", backupList(previous, invalidExpiration), "UNKNOWN", 2},
		{"missing completion", backupList(previous, missingCompletion), "UNKNOWN", 2},
		{"malformed completion", backupList(previous, invalidCompletion), "UNKNOWN", 2},
		{"completion before the scheduled start", backupList(previous, earlyCompletion), "UNKNOWN", 2},
		{"completion in the future", backupList(previous, futureCompletion), "UNKNOWN", 2},
		{"missing progress", backupList(previous, latest), "UNKNOWN", 2},
		{"missing count", backupList(previous, backupWithProgress(latest, `{"totalItems":50000}`)), "UNKNOWN", 2},
		{"string count", backupList(previous, backupWithProgress(latest, `{"itemsBackedUp":"50000"}`)), "UNKNOWN", 2},
		{"fractional count", backupList(previous, backupWithProgress(latest, `{"itemsBackedUp":49999.5}`)), "UNKNOWN", 2},
		{"zero count", backupList(previous, backupWithProgress(latest, `{"itemsBackedUp":0}`)), "UNKNOWN", 2},
		{"negative count", backupList(previous, backupWithProgress(latest, `{"itemsBackedUp":-1}`)), "UNKNOWN", 2},
		{"no eligible backup", backupList(running, manual), "UNKNOWN", 2},
		{"empty list", backupList(), "UNKNOWN", 2},
		{"invalid scheduled date", backupList(previous, invalidName), "UNKNOWN", 2},
		{"partial list", `{"metadata":{"continue":"next"},"items":[` + within + `]}`, "UNKNOWN", 2},
		{"missing items", `{"metadata":{}}`, "UNKNOWN", 2},
		{"unreadable list", `{"items":[`, "UNKNOWN", 2},
		{"read failure", "", "UNKNOWN", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := func(_ context.Context, path string) ([]byte, error) {
				if path != "/apis/velero.io/v1/namespaces/velero/backups?labelSelector=velero.io/schedule-name%3Dvelero-daily-full" {
					t.Fatalf("unexpected API target %q", path)
				}
				if tc.body == "" {
					return nil, errEvidence
				}
				return []byte(tc.body), nil
			}
			var out strings.Builder
			if got := checkVeleroRestoreEnvelope(context.Background(), read, now, &out); got != tc.code {
				t.Errorf("Velero restore envelope exit code = %d, want %d", got, tc.code)
			}
			if want := "velero_restore_envelope=" + tc.envelope + "\n"; out.String() != want {
				t.Errorf("Velero restore envelope output = %q, want %q", out.String(), want)
			}
		})
	}
}

func backupWithProgress(backup, progress string) string {
	return strings.Replace(backup, `"status":{`, `"status":{"progress":`+progress+`,`, 1)
}
