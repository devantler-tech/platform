package main

import (
	"errors"
	"slices"
	"time"
)

var errKubescapeArchiveWitness = errors.New("the exact backup has no matching before-and-after Kubescape scan witness")

type kubescapeScanRecord struct {
	Expected        kubescapeReplaySample
	ResourceVersion string
	Created         time.Time
}

// Each capture records the native serving graph, the current independent
// backup receipt, and two matching application reads in its time window.
type kubescapeWitnessCapture struct {
	Started, Completed time.Time
	Storage            kubescapeServingStorage
	Backup             rustFSBackupReceipt
	Records            map[string]kubescapeScanRecord
}

func prepareKubescapeArchiveReplay(run string, source kubescapeQualifiedArchive,
	before, after kubescapeWitnessCapture, helper, verifier, executor string,
) (kubescapeReplayAssets, error) {
	samples, err := bindKubescapeArchiveWitness(source, before, after)
	if err != nil {
		return kubescapeReplayAssets{}, err
	}
	assets, err := makeKubescapeReplayAssets(run, source.Source.Pod, source.Source.Backup, helper, verifier, executor, samples)
	if err != nil {
		return kubescapeReplayAssets{}, err
	}
	if schedule := source.Source.BackupSchedule; schedule != "" {
		if len(schedule) > 63 || !kubeName.MatchString(schedule) {
			return kubescapeReplayAssets{}, errKubescapeArchiveWitness
		}
		valueObject(assets.Restore.restore, "metadata")["annotations"] = object{filesystemReplaySchedule: schedule}
	}
	return assets, nil
}

func bindKubescapeArchiveWitness(source kubescapeQualifiedArchive, before, after kubescapeWitnessCapture) ([]kubescapeReplaySample, error) {
	backup := source.Source.Backup
	if !backup.valid() || !before.Backup.valid() ||
		before.Storage != source.Storage || after.Storage != source.Storage ||
		source.Source.Claim != source.Storage.Claim || source.Source.Pod != source.Storage.Pod ||
		before.Backup.Parent.UID == backup.Parent.UID || before.Backup.Transfer.UID == backup.Transfer.UID || after.Backup != backup ||
		before.Backup.Location != backup.Location || before.Backup.LocationSpec != backup.LocationSpec ||
		before.Backup.Repository != backup.Repository || before.Backup.RepositorySpec != backup.RepositorySpec ||
		before.Started.IsZero() || !before.Started.Before(before.Completed) || !before.Completed.Before(source.Starts) ||
		!source.Starts.Before(source.Completes) || !source.Completes.Before(after.Started) ||
		!after.Started.Before(after.Completed) || !after.Completed.Before(source.Expires) ||
		len(before.Records) < 3 || len(before.Records) > 8 || len(before.Records) != len(after.Records) {
		return nil, errKubescapeArchiveWitness
	}

	keys := make([]string, 0, len(before.Records))
	seenUIDs := make(map[string]bool, len(before.Records))
	for key, earlier := range before.Records {
		later, ok := after.Records[key]
		sample := earlier.Expected
		if !ok || len(key) > 253 || !kubeName.MatchString(key) || sample.Name != key || sample.Namespace != kubescapeReplayNamespace ||
			!isolationUID.MatchString(sample.UID) || seenUIDs[sample.UID] || !retentionDigest.MatchString(sample.SpecHash) ||
			earlier.ResourceVersion == "" || earlier.Created.IsZero() || !earlier.Created.Before(before.Started) ||
			later.Expected.Namespace != sample.Namespace || later.Expected.Name != sample.Name || later.Expected.UID != sample.UID ||
			!earlier.Created.Equal(later.Created) || later.ResourceVersion == "" || !retentionDigest.MatchString(later.Expected.SpecHash) {
			return nil, errKubescapeArchiveWitness
		}
		seenUIDs[sample.UID] = true
		// A scan refresh between captures can legitimately advance its
		// version. It cannot witness the archived payload for this replay.
		if earlier.ResourceVersion != later.ResourceVersion {
			continue
		}
		if sample.SpecHash != later.Expected.SpecHash {
			return nil, errKubescapeArchiveWitness
		}
		keys = append(keys, key)
	}
	if len(keys) < 3 {
		return nil, errKubescapeArchiveWitness
	}
	slices.Sort(keys)
	samples := make([]kubescapeReplaySample, 0, len(keys))
	for _, key := range keys {
		samples = append(samples, before.Records[key].Expected)
	}
	return samples, nil
}
