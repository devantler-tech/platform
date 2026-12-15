package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func kubescapeWitnessFixtureID(run string, uid int) benchmarkResource {
	return benchmarkResource{Name: kubescapeWitnessReceiptPrefix + run, Namespace: kubescapeReplayJournalNamespace, UID: rustFSFixtureUID(uid)}
}

func kubescapeReplayWitnessFixture() (kubescapeQualifiedArchive, kubescapeWitnessCapture, kubescapeWitnessCapture) {
	archived, backup, _, _, _ := kubescapeReplayAssetsFixture()
	serving := kubescapeServingStorage{Pod: archived,
		Claim:  benchmarkResource{Name: kubescapeServingClaim, Namespace: kubescapeReplayNamespace, UID: rustFSFixtureUID(61)},
		PV:     benchmarkResource{Name: "source-pv", UID: rustFSFixtureUID(62)},
		Volume: benchmarkResource{Name: "source-pv", Namespace: "longhorn-system", UID: rustFSFixtureUID(63)}}
	start := time.Date(2026, 12, 16, 2, 0, 0, 0, time.UTC)
	source := kubescapeQualifiedArchive{Storage: serving, Source: kubescapeReplaySource{Pod: archived, Claim: serving.Claim, Backup: backup},
		Starts: start, Completes: start.Add(30 * time.Minute), Expires: start.Add(14 * 24 * time.Hour)}
	capture := func(starts time.Time, receipt rustFSBackupReceipt) kubescapeWitnessCapture {
		records := map[string]kubescapeScanRecord{}
		for _, name := range []string{"scan-c", "scan-a", "scan-b"} {
			records[name] = kubescapeScanRecord{
				Expected: kubescapeReplaySample{
					Namespace: kubescapeReplayNamespace, Name: name, UID: rustFSFixtureUID(int(name[len(name)-1])), SpecHash: strings.Repeat("a", 64),
				},
				ResourceVersion: "100", Created: start.Add(-2 * time.Hour),
			}
		}
		return kubescapeWitnessCapture{Started: starts, Completed: starts.Add(time.Second),
			Storage: serving, Backup: receipt, Records: records}
	}
	olderBackup := backup
	olderBackup.Parent = benchmarkResource{Name: "daily-earlier", UID: rustFSFixtureUID(76), Namespace: "velero"}
	olderBackup.Transfer = benchmarkResource{Name: "earlier-transfer", UID: rustFSFixtureUID(77), Namespace: "velero"}
	return source, capture(start.Add(-time.Hour), olderBackup), capture(start.Add(time.Hour), backup)
}

func TestPrepareKubescapeArchiveReplayRequiresTheWitnessToBracketTheExactBackup(t *testing.T) {
	_, backup, helper, verifier, _ := kubescapeReplayAssetsFixture()
	archive, _, _ := kubescapeReplayWitnessFixture()
	for _, test := range []struct {
		name  string
		alter func(before, after *kubescapeWitnessCapture)
		want  bool
	}{
		{name: "both captures agree", want: true},
		{name: "prior read overlapped the backup", alter: func(before, _ *kubescapeWitnessCapture) { before.Completed = archive.Starts }},
		{name: "follow-up read before completion", alter: func(_, after *kubescapeWitnessCapture) { after.Started = archive.Completes }},
		{name: "follow-up after expiry", alter: func(_, after *kubescapeWitnessCapture) { after.Completed = archive.Expires }},
		{name: "prior read already selected the restore source", alter: func(before, _ *kubescapeWitnessCapture) { before.Backup = backup }},
		{name: "prior read reused the restore transfer", alter: func(before, _ *kubescapeWitnessCapture) { before.Backup.Transfer = backup.Transfer }},
		{name: "repository changed", alter: func(before, _ *kubescapeWitnessCapture) {
			before.Backup.RepositorySpec = strings.Repeat("d", 64)
		}},
		{name: "wrong transfer", alter: func(_, after *kubescapeWitnessCapture) { after.Backup.Transfer.UID = rustFSFixtureUID(90) }},
		{name: "volume ownership changed", alter: func(_, after *kubescapeWitnessCapture) { after.Storage.Volume.UID = rustFSFixtureUID(91) }},
		{name: "changed scan", alter: func(_, after *kubescapeWitnessCapture) {
			changed := after.Records["scan-a"]
			changed.Expected.SpecHash = strings.Repeat("e", 64)
			after.Records["scan-a"] = changed
		}},
		{name: "matching content but later scan resource version", alter: func(_, after *kubescapeWitnessCapture) {
			changed := after.Records["scan-a"]
			changed.ResourceVersion = "101"
			after.Records["scan-a"] = changed
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			source, before, after := kubescapeReplayWitnessFixture()
			if test.alter != nil {
				test.alter(&before, &after)
			}
			assets, err := prepareKubescapeArchiveReplay(kubescapeReplayTestRun, source, before, after, helper, verifier, kubescapeReplayTestExecutor)
			if !test.want {
				if err == nil {
					t.Fatal("an incomplete or mismatched witness created restore assets")
				}
				return
			}
			var records []kubescapeReplaySample
			if err != nil || json.Unmarshal([]byte(text(assets.Witness, "data", "samples.json")), &records) != nil ||
				len(records) != 3 || records[0].Name != "scan-a" || records[1].Name != "scan-b" || records[2].Name != "scan-c" {
				t.Fatalf("the exact backup did not produce the deterministic verifier input: %v", err)
			}
			request := kubescapeReplayRequest{
				Run: kubescapeReplayTestRun, Source: strings.Repeat("a", 40), PlatformDigest: "sha256:" + strings.Repeat("b", 64),
				Verifier: kubescapeVerifierRelease{Source: strings.Repeat("f", 40), Index: "sha256:" + strings.Repeat("c", 64), Manifest: "sha256:" + strings.Repeat("d", 64)},
				BeforeID: kubescapeWitnessFixtureID("83881", 170), AfterID: kubescapeWitnessFixtureID("83882", 171),
				Before: before, After: after,
			}
			digest, err := request.verifiedConfirmation(source)
			if err != nil || !retentionDigest.MatchString(digest) {
				t.Fatalf("the complete replay plan has no confirmation: %v", err)
			}
			request.Verifier.Manifest = "sha256:" + strings.Repeat("e", 64)
			changed, err := request.verifiedConfirmation(source)
			if err != nil || changed == digest {
				t.Fatal("confirmation did not bind the exact signed platform image")
			}
			request.Verifier.Manifest = "sha256:" + strings.Repeat("d", 64)
			request.AfterID.UID = rustFSFixtureUID(172)
			changed, err = request.verifiedConfirmation(source)
			if err != nil || changed == digest {
				t.Fatal("confirmation did not bind the native witness resource")
			}
			request.PlatformDigest = "unverified"
			if _, err := request.verifiedConfirmation(source); err == nil {
				t.Fatal("an unverified platform digest passed confirmation")
			}
		})
	}
}

func TestPrepareKubescapeArchiveReplayRecordsScheduleWithoutSelectingIt(t *testing.T) {
	source, before, after := kubescapeReplayWitnessFixture()
	_, _, helper, verifier, _ := kubescapeReplayAssetsFixture()
	source.Source.BackupSchedule = "velero-daily-full"
	assets, err := prepareKubescapeArchiveReplay(kubescapeReplayTestRun, source, before, after, helper, verifier, kubescapeReplayTestExecutor)
	if err != nil {
		t.Fatal(err)
	}
	restore := assets.Restore.restore
	if text(restore, "spec", "backupName") != source.Source.Backup.Parent.Name || value(restore, "spec", "scheduleName") != nil ||
		text(restore, "metadata", "annotations", filesystemReplaySchedule) != source.Source.BackupSchedule {
		t.Fatal("the restore must request the exact backup and retain its observed schedule for readback")
	}
	pending := cloneKubescapeReplayFixture(restore)
	valueObject(pending, "metadata")["uid"] = rustFSFixtureUID(106)
	valueObject(pending, "metadata")["resourceVersion"] = "3"
	pending["status"] = object{"phase": "New"}
	if !filesystemReplayRestoreMatches(pending, restore, benchmarkIdentity(pending), kubescapeReplayOwner, kubescapeReplayTestRun) {
		t.Fatal("the pre-validation restore was rejected before Velero could write its schedule")
	}
}

func TestKubescapeReplayWitnessUsesOnlyStableVersionsFromABoundedSample(t *testing.T) {
	source, before, after := kubescapeReplayWitnessFixture()
	refreshed := before.Records["scan-a"]
	refreshed.Expected.Name = "refreshed"
	refreshed.Expected.UID = rustFSFixtureUID(107)
	before.Records[refreshed.Expected.Name] = refreshed
	refreshed.ResourceVersion = "101"
	refreshed.Expected.SpecHash = strings.Repeat("b", 64)
	after.Records[refreshed.Expected.Name] = refreshed
	samples, err := bindKubescapeArchiveWitness(source, before, after)
	if err != nil || len(samples) != 3 || samples[0].Name != "scan-a" || samples[1].Name != "scan-b" || samples[2].Name != "scan-c" {
		t.Fatalf("the independently verified records did not form the complete witness: %v", err)
	}
	refreshed.ResourceVersion = before.Records[refreshed.Expected.Name].ResourceVersion
	after.Records[refreshed.Expected.Name] = refreshed
	if _, err := bindKubescapeArchiveWitness(source, before, after); err == nil {
		t.Fatal("a conflicting payload at the same native resource version entered the witness")
	}
}
