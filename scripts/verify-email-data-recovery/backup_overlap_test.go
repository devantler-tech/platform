package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// Every object of both modes, as it is created.
func TestNoObjectOfARunCanEnterABackup(t *testing.T) {
	i := rehearsalInvocation(t)
	accounts, err := setupSecret(i, mailAccounts{})
	if err != nil {
		t.Fatal(err)
	}
	pods := []object{recoveryReader(i, fixtureImage), rehearsalMigrate(i, fixtureV1Image), rehearsalSetup(i, fixtureV1Image), rehearsalRetire(i, fixtureV1Image), rehearsalServer(i, fixtureV1Image)}
	all := append(recoveryResources(i, "k", "a"), migratedStorage(i), accounts, backupManifest(i), downloadManifest(i, "s"))
	for _, o := range append(all, pods...) {
		m := child(o, "metadata")
		// Velero 1.18.4: pkg/apis/velero/v1/labels_annotations.go.
		if child(m, "labels")["velero.io/exclude-from-backup"] != "true" {
			t.Errorf("%s/%s can enter a backup", text(o, "kind"), text(m, "name"))
		}
	}
	for _, pod := range pods {
		var names []string
		for _, volume := range items(child(pod, "spec"), "volumes") {
			names = append(names, text(volume, "name"))
		}
		if got := child(child(pod, "metadata"), "annotations")["backup.velero.io/backup-volumes-excludes"]; len(names) < 3 || got != strings.Join(names, ",") {
			t.Errorf("the volumes %v are excluded as %v", names, got)
		}
	}
}

func TestAdmissionCannotPutAnObjectIntoABackup(t *testing.T) {
	want := recoveryReader(resourceTestInvocation(t), fixtureImage)
	for name, change := range map[string]func(object){
		"unchanged":       func(object) {},
		"label":           func(m object) { delete(child(m, "labels"), excludedFromBackup) },
		"other label":     func(m object) { child(m, "labels")[excludedFromBackup] = "false" },
		"annotation":      func(m object) { delete(child(m, "annotations"), volumesExcludedByName) },
		"fewer volumes":   func(m object) { child(m, "annotations")[volumesExcludedByName] = "data" },
		"another comment": func(m object) { child(m, "annotations")["kyverno.io/x"] = "y" },
	} {
		data, _ := json.Marshal(want)
		var actual object
		_ = json.Unmarshal(data, &actual)
		change(child(actual, "metadata"))
		if got := unexcluded(want, actual); got != (name != "unchanged" && name != "another comment") {
			t.Errorf("%s: %t", name, got)
		}
	}
	d, api := newBoundaryDriver()
	api.admit = func(o object) { delete(child(child(o, "metadata"), "labels"), excludedFromBackup) }
	if _, err := d.create(t.Context(), recoveryResources(d.i, "k", "a")[0]); err == nil || err.Error() != "admission" || !d.uncertain {
		t.Fatalf("an object that lost its label was accepted: %v", err)
	}
}

func TestARunNeverOverlapsABackup(t *testing.T) {
	now := time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)
	schedule := func(expression, last string, included ...any) object {
		return object{"kind": "Schedule", "metadata": object{"namespace": "velero", "creationTimestamp": "2026-01-01T00:00:00Z"}, "spec": object{"schedule": expression, "template": object{"includedNamespaces": included}}, "status": object{"lastBackup": last}}
	}
	backup := func(phase string, included ...any) object {
		return object{"kind": "Backup", "metadata": object{"namespace": "velero"}, "spec": object{"includedNamespaces": included}, "status": object{"phase": phase}}
	}
	daily := schedule("17 2 * * *", "2026-11-30T02:17:00Z", "*")
	changed := func(change func(object)) object {
		o := schedule("17 2 * * *", "2026-11-30T02:17:00Z", "*")
		change(o)
		return o
	}
	for name, test := range map[string]struct {
		objects []object
		stage   string
		at      time.Time
	}{
		"clear":         {objects: []object{daily, backup("Completed", "*")}},
		"soon":          {objects: []object{daily}, at: now.Add(33 * time.Minute), stage: "backup-scheduled"},
		"just not soon": {objects: []object{daily}, at: now.Add(31 * time.Minute)},
		"overdue":       {objects: []object{schedule("17 2 * * *", "2026-11-28T02:17:00Z", "*")}, stage: "backup-scheduled"},
		"never ran":     {objects: []object{schedule("17 2 * * *", "", "*")}, stage: "backup-scheduled"},
		"skipped": {objects: []object{changed(func(o object) {
			child(o, "status")["lastBackup"] = "2026-11-28T02:17:00Z"
			child(o, "status")["lastSkipped"] = "2026-11-30T02:17:00Z"
		})}},
		"another schedule is soon": {objects: []object{daily, schedule("*/10 * * * *", "2026-12-01T00:50:00Z", "*")}, stage: "backup-scheduled"},
		"another namespace":        {objects: []object{daily, schedule("*/10 * * * *", "2026-12-01T00:50:00Z", "openbao")}},
		"every namespace":          {objects: []object{schedule("*/10 * * * *", "2026-12-01T00:50:00Z")}, stage: "backup-scheduled"},
		"a pattern":                {objects: []object{schedule("*/10 * * * *", "2026-12-01T00:50:00Z", "email-*")}, stage: "backup-scheduled"},
		"this namespace":           {objects: []object{schedule("*/10 * * * *", "2026-12-01T00:50:00Z", "a", "email-data-recovery-12345678901")}, stage: "backup-scheduled"},
		"paused":                   {objects: []object{changed(func(o object) { child(o, "spec")["paused"] = true; child(o, "spec")["schedule"] = "* * * * *" })}},
		"not understood":           {objects: []object{schedule("@every 24h", "2026-11-30T02:17:00Z", "*")}, stage: "backup-scheduled"},
		"another zone":             {objects: []object{schedule("CRON_TZ=Asia/Tokyo 17 2 * * *", "2026-11-30T02:17:00Z", "*")}, stage: "backup-scheduled"},
		"no times":                 {objects: []object{changed(func(o object) { delete(o, "status"); delete(child(o, "metadata"), "creationTimestamp") })}, stage: "backup-scheduled"},
		"new schedule": {objects: []object{changed(func(o object) {
			child(o, "metadata")["creationTimestamp"] = "2026-11-30T12:00:00Z"
			delete(o, "status")
		})}},
		"no schedules":         {stage: "backup-scheduled"},
		"new":                  {objects: []object{daily, backup("", "*")}, stage: "backup-in-progress"},
		"in progress":          {objects: []object{daily, backup("InProgress", "*")}, stage: "backup-in-progress"},
		"uploading":            {objects: []object{daily, backup("WaitingForPluginOperations")}, stage: "backup-in-progress"},
		"finalizing":           {objects: []object{daily, backup("FinalizingPartiallyFailed", "*")}, stage: "backup-in-progress"},
		"queued":               {objects: []object{daily, backup("Queued", "*")}, stage: "backup-in-progress"},
		"of another namespace": {objects: []object{daily, backup("InProgress", "openbao")}},
		"over":                 {objects: []object{daily, backup("PartiallyFailed", "*"), backup("Failed", "*"), backup("FailedValidation", "*"), backup("Deleting", "*")}},
	} {
		t.Run(name, func(t *testing.T) {
			c := &rehearsalCluster{t: t, objects: map[string]object{}}
			for n, o := range test.objects {
				c.objects[string(rune('a'+n))] = o
			}
			at := now
			if !test.at.IsZero() {
				at = test.at
			}
			for _, i := range []invocation{resourceTestInvocation(t), rehearsalInvocation(t)} {
				d := &recoveryDriver{k: c, i: i}
				err := d.noBackupOverlap(t.Context(), at)
				if (err == nil) != (test.stage == "") || err != nil && d.stage != test.stage {
					t.Fatalf("stage %s: %v", d.stage, err)
				}
			}
		})
	}
	if recoveryLongest < recoveryRunLimit+recoveryCleanupLimit {
		t.Fatal("the longest run is longer than the guard covers")
	}
}

func TestCronExpressions(t *testing.T) {
	at := func(text string) time.Time {
		parsed, err := time.Parse("2006-01-02 15:04", text)
		if err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	for _, test := range []struct {
		expression, after, until string
		due                      bool
	}{
		{"17 2 * * *", "2026-12-01 02:17", "2026-12-02 02:16", false},
		{"17 2 * * *", "2026-12-01 02:16", "2026-12-01 02:17", true},
		{"*/15 8-10/2 * * *", "2026-12-01 08:45", "2026-12-01 09:59", false},
		{"*/15 8-10/2 * * *", "2026-12-01 08:44", "2026-12-01 08:45", true},
		{"5/20 * * * *", "2026-12-01 08:25", "2026-12-01 08:45", true},
		{"5/20 * * * *", "2026-12-01 08:25", "2026-12-01 08:44", false},
		{"0 0 1,15 * *", "2026-12-01 00:00", "2026-12-14 23:59", false},
		{"0 0 1,15 * *", "2026-12-14 23:59", "2026-12-15 00:00", true},
		{"0 0 * * 0", "2026-12-01 00:00", "2026-12-05 23:59", false},
		{"0 0 * * 0", "2026-12-01 00:00", "2026-12-06 00:00", true},
		{"0 0 13 * 5", "2026-12-01 00:00", "2026-12-04 00:00", true},
		{"0 0 13 * 5", "2026-12-12 00:00", "2026-12-13 00:00", true},
		{"0 0 */2 * 5", "2026-12-03 00:00", "2026-12-04 23:59", false},
		{"0 0 29 2 *", "2026-12-01 00:00", "2027-12-01 00:00", false},
		{"0 0 29 2 *", "2026-12-01 00:00", "2028-02-29 00:00", true},
		{"0 0 * 3 *", "2026-12-01 00:00", "2027-02-28 23:59", false},
		{"0 0 * * *", "1990-01-01 00:00", "2026-12-01 00:00", true},
	} {
		if due, err := dueBy(test.expression, at(test.after), at(test.until)); err != nil || due != test.due {
			t.Errorf("%+v: %t %v", test, due, err)
		}
	}
	for _, expression := range []string{"", "@daily", "* * * *", "* * * * * *", "60 * * * *", "* 24 * * *", "* * 0 * *", "* * 32 * *", "* * * 13 *", "* * * 0 *", "* * * * 7", "* * * * MON", "*/0 * * * *", "*/x * * * *", "5-1 * * * *", "-1 * * * *", "1,, * * * *", "TZ=UTC 17 2 * * *"} {
		if _, err := dueBy(expression, at("2026-12-01 00:00"), at("2026-12-01 01:00")); err == nil {
			t.Errorf("%q was understood", expression)
		}
	}
}
