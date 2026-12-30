package main

import (
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

func newNightlyCopy(t *testing.T) *rehearsalFixture {
	t.Helper()
	f := newRehearsal(t)
	env := confirmedInvocation()
	env["EMAIL_DATA_RECOVERY_CONFIRM"] = nightlyCopyConfirm
	i, err := authorizeDataRecovery(func(k string) string { return env[k] })
	if err != nil || !i.rehearsal || !i.copyOnly || i.migrates() || i.readOnly || i.backupOnly {
		t.Fatalf("the confirmed check of the copy did not get its own scope: %v", err)
	}
	f.driver.i, f.mail.messages = i, len(f.mail.mails)
	child(f.cluster.objects[cleanupKey("Backup", "velero", "daily")], "metadata")["labels"] = object{"velero.io/schedule-name": nightlySchedule}
	return f
}

func TestNightlyCopyIsReadAndRemoved(t *testing.T) {
	f := newNightlyCopy(t)
	before := len(f.cluster.objects)
	receipt, rc := f.run(t.Context())
	want := regexp.MustCompile(`^EMAIL_NIGHTLY_COPY=PASS stage=complete backup_age_minutes=(299|300) restore_seconds=[0-9]+ total_seconds=[0-9]+ cleanup=VERIFIED\n$`)
	if rc != 0 || !want.MatchString(receipt) {
		t.Fatalf("exit %d, receipt %q", rc, receipt)
	}
	if left := f.left(); len(left) != 0 || len(f.cluster.objects) != before || len(f.driver.refs) != 0 {
		t.Fatalf("the check left %v", left)
	}
	if !reflect.DeepEqual(f.mail.users, map[string]bool{companyMailbox + "%restore": true}) {
		t.Fatalf("the copy was read as another user: %v", f.mail.users)
	}
	if f.mail.box != nil || f.mail.message != nil {
		t.Fatal("the check wrote to the copy")
	}
	steps := []string{"Pod/reader", "DataDownload/" + f.driver.i.namespace + "-download"}
	if got := f.cluster.created; !slices.Equal(got[len(got)-len(steps):], steps) || slices.ContainsFunc(got, func(name string) bool { return strings.Contains(name, "Backup") }) {
		t.Fatalf("the check made %v", got)
	}
}

func TestNightlyCopyReportsWhatItCannotRead(t *testing.T) {
	for name, test := range map[string]struct {
		change      func(*rehearsalFixture)
		want, stage string
	}{
		"no message":        {func(f *rehearsalFixture) { f.mail.mails = nil }, "FAILED", "reader-contents-read-get-shape"},
		"no bytes":          {func(f *rehearsalFixture) { f.mail.contents = nil }, "FAILED", "reader-contents-read-download-shape"},
		"counts disagree":   {func(f *rehearsalFixture) { f.mail.messages++ }, "FAILED", "reader-census-comparison"},
		"census refused":    {func(f *rehearsalFixture) { f.mail.refuse = "Identity/get" }, "FAILED", "reader-census-identities"},
		"reader stopped":    {func(f *rehearsalFixture) { f.exits["reader"] = 1 }, "UNVERIFIED", "storage-proof"},
		"open to a network": {func(f *rehearsalFixture) { f.openAt("Pod/reader") }, "FAILED", "reader-isolation"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newNightlyCopy(t)
			test.change(f)
			receipt, rc := f.run(t.Context())
			if rc != 2 || !strings.HasPrefix(receipt, "EMAIL_NIGHTLY_COPY="+test.want+" stage="+test.stage+" ") || !strings.HasSuffix(receipt, " cleanup=VERIFIED\n") || len(f.left()) != 0 {
				t.Fatalf("exit %d, receipt %q, left %v", rc, receipt, f.left())
			}
		})
	}
}

// A newer backup that somebody asked for is not the nightly one.
func TestNightlyCopyComesFromTheSchedule(t *testing.T) {
	f := newNightlyCopy(t)
	f.driver.source = sourceIdentity{claimUID: "serving-claim-uid", volume: servingVolume}
	manual, backup := backupReceipt("manual", time.Hour, 20*time.Hour)
	child(manual, "status")["snapshotID"] = strings.Repeat("a", 32)
	f.cluster.objects["manual"], f.cluster.objects[cleanupKey("Backup", "velero", "manual")] = manual, backup
	if snapshot, _, err := f.driver.newestBackup(t.Context()); err != nil || snapshot != "0123456789abcdef0123456789abcdef" {
		t.Fatalf("selected %q: %v", snapshot, err)
	}
	delete(f.cluster.objects, cleanupKey("Backup", "velero", "daily"))
	if snapshot, _, err := f.driver.newestBackup(t.Context()); err == nil {
		t.Fatalf("selected the backup that somebody asked for: %q", snapshot)
	}
}

// The check may make only what it reads the copy with.
func TestNightlyCopyScope(t *testing.T) {
	i := newNightlyCopy(t).driver.i
	if i.replicas() != 1 || rehearsalInvocation(t).replicas() != 3 || resourceTestInvocation(t).replicas() != 3 {
		t.Fatal("only the check of the nightly copy may use a volume with one replica")
	}
	for _, ref := range [][3]string{{"Pod", i.namespace, "reader"}, {"PersistentVolumeClaim", i.namespace, "data"}, {"DataDownload", "velero", i.namespace + "-download"}} {
		if !i.permitsMutation(ref[0], ref[1], ref[2]) {
			t.Fatalf("the check cannot make %v", ref)
		}
	}
	for _, ref := range [][3]string{{"Backup", "velero", i.namespace + "-backup"}, {"Pod", i.namespace, "migrate"}, {"Pod", i.namespace, "server"}, {"PersistentVolumeClaim", i.namespace, migratedClaim}, {"Secret", i.namespace, setupInputs}, {"Pod", "private-mail", "private-mail-0"}, {"PersistentVolumeClaim", "private-mail", servingClaim}} {
		if i.permitsMutation(ref[0], ref[1], ref[2]) {
			t.Fatalf("the check can change %v", ref)
		}
	}
}
