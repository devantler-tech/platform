package main

import (
	"reflect"
	"strings"
	"testing"
)

func TestHistoricalRootBackupSelectsOnlyTheReadOnlyArchive(t *testing.T) {
	a, err := newReleasedV1ArchiveAssets("1234", strings.Repeat("a", 40), historicalRootArchiveWorker, historicalRootArchiveCapacity)
	if err != nil {
		t.Fatal(err)
	}
	pod, backup := historicalRootBackupAssets(a, "5678")
	spec := valueObject(pod, "spec")
	volumes := value(spec, "volumes").([]any)
	containers := value(spec, "containers").([]any)
	mounts := value(containers[0].(object), "volumeMounts").([]any)
	if len(volumes) != 2 || len(containers) != 1 || len(mounts) != 2 ||
		text(pod, "metadata", "annotations", historicalRootBackupOptIn) != "data" ||
		text(pod, "metadata", "labels", historicalRootBackupLabel) != "5678" ||
		value(pod, "metadata", "labels", "velero.io/exclude-from-backup") != nil ||
		value(spec, "automountServiceAccountToken") != false ||
		text(volumes[0].(object), "persistentVolumeClaim", "claimName") != releasedV1ArchiveDestination ||
		value(volumes[0].(object), "persistentVolumeClaim", "readOnly") != true ||
		text(mounts[0].(object), "name") != "data" || value(mounts[0].(object), "readOnly") != true {
		t.Fatal("backup reader can select an unintended volume")
	}
	if !reflect.DeepEqual(value(backup, "spec", "includedNamespaces"), []any{a.scope()}) ||
		!reflect.DeepEqual(value(backup, "spec", "includedResources"), []any{"pods"}) ||
		text(backup, "spec", "labelSelector", "matchLabels", historicalRootBackupLabel) != "5678" ||
		text(backup, "spec", "storageLocation") != "default" || value(backup, "spec", "snapshotVolumes") != false ||
		value(backup, "spec", "snapshotMoveData") != false || value(backup, "spec", "defaultVolumesToFsBackup") != false {
		t.Fatal("backup includes an unintended resource or transfer method")
	}
	if value(a.destination(), "metadata", "labels", "velero.io/exclude-from-backup") != "true" {
		t.Fatal("explicit backup broadened archive claim enrollment")
	}
}

func TestHistoricalRootBackupRejectsBroadenedVeleroObjects(t *testing.T) {
	a, err := newReleasedV1ArchiveAssets("1234", strings.Repeat("a", 40), historicalRootArchiveWorker, historicalRootArchiveCapacity)
	if err != nil {
		t.Fatal(err)
	}
	_, wanted := historicalRootBackupAssets(a, "5678")
	for _, trial := range []struct {
		name string
		edit func(object)
	}{
		{name: "scoped"},
		{name: "other location", edit: func(o object) { valueObject(o, "spec")["storageLocation"] = "elsewhere" }},
		{name: "snapshots", edit: func(o object) { valueObject(o, "spec")["snapshotVolumes"] = true }},
		{name: "other pods", edit: func(o object) { valueObject(o, "spec")["labelSelector"] = object{} }},
		{name: "broader resources", edit: func(o object) { valueObject(o, "spec")["includedResources"] = []any{"pods", "secrets"} }},
		{name: "resource policy", edit: func(o object) { valueObject(o, "spec")["resourcePolicy"] = object{"name": "other"} }},
		{name: "cluster resources", edit: func(o object) { valueObject(o, "spec")["includeClusterResources"] = true }},
	} {
		t.Run(trial.name, func(t *testing.T) {
			_, seen := historicalRootBackupAssets(a, "5678")
			meta := valueObject(seen, "metadata")
			meta["uid"], meta["resourceVersion"] = "11111111-1111-4111-8111-111111111111", "42"
			if trial.edit != nil {
				trial.edit(seen)
			}
			if historicalRootBackupMatches(seen, wanted) != (trial.edit == nil) {
				t.Fatal("Velero scope was not enforced")
			}
		})
	}
}
