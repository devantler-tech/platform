package main

import (
	"testing"
	"time"
)

func TestLatestKubescapeArchiveNeverFallsBackFromAmbiguousNewestTransfer(t *testing.T) {
	now := time.Date(2026, 12, 15, 14, 0, 0, 0, time.UTC)
	pod, _, _, _, _ := kubescapeReplayAssetsFixture()
	serving := kubescapeServingStorage{Pod: pod, Claim: benchmarkResource{
		Name: kubescapeServingClaim, Namespace: kubescapeReplayNamespace, UID: rustFSFixtureUID(61),
	}}
	parent := func(name string, id int, starts time.Time) object {
		return rustFSObject("velero.io/v1", "Backup", "velero", name, id,
			object{"storageLocation": "default"},
			object{"phase": "Completed", "startTimestamp": starts.Format(time.RFC3339)})
	}
	child := func(owner object, name string, id int) object {
		o := rustFSObject("velero.io/v1", "PodVolumeBackup", "velero", name, id, object{"pod": object{
			"kind": "Pod", "namespace": serving.Pod.Namespace, "name": serving.Pod.Name, "uid": serving.Pod.UID,
		}}, nil)
		valueObject(o, "metadata")["labels"] = object{
			"velero.io/backup-name": text(owner, "metadata", "name"), "velero.io/backup-uid": text(owner, "metadata", "uid"),
			"velero.io/pvc-uid": serving.Claim.UID,
		}
		return o
	}
	old := parent("daily-old", 62, now.Add(-24*time.Hour))
	newer := parent("daily-new", 63, now.Add(-12*time.Hour))
	oldCopy := child(old, "old-data", 64)
	newCopy := child(newer, "new-data", 65)
	duplicate := child(newer, "duplicate-data", 66)
	tied := parent("daily-tied", 67, now.Add(-12*time.Hour))

	for _, test := range []struct {
		name      string
		parents   []object
		transfers []object
		want      benchmarkResource
	}{
		{"newest native transfer", []object{newer, old}, []object{oldCopy, newCopy}, benchmarkIdentity(newCopy)},
		{"no fallback from duplicate", []object{newer, old}, []object{oldCopy, newCopy, duplicate}, benchmarkResource{}},
		{"equal start is ambiguous", []object{old, newer, tied}, []object{oldCopy, newCopy, child(tied, "tied-data", 68)}, benchmarkResource{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, got := latestKubescapeArchive(serving, test.parents, test.transfers, now)
			if benchmarkIdentity(got) != test.want {
				t.Fatal("the selected transfer does not match the exact archive window")
			}
		})
	}
}
