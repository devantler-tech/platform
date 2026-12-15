package main

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

func TestCorootPrometheusOffsiteRecoveryBindsStoppedTransferAndDisjointStorage(t *testing.T) {
	r := prometheusReplayRecordFixture()
	d := r.Recovered
	id := func(name, ns string, number int) benchmarkResource {
		return benchmarkResource{Name: name, Namespace: ns, UID: prometheusTestIdentity("", number).UID}
	}
	a := corootPrometheusReplayAttempt{Run: r.Run, Source: r.Source,
		Observation: corootPrometheusReplayObservation{Original: r.Original, Archive: r.Archive},
		Assets: []benchmarkResource{
			id(d.Restore.Name, "", 90), id(d.Restore.Name, "", 91), id(d.Restore.Name, "", 92),
			id(d.Restore.Name, d.Restore.Name, 93), d.Claim, id(d.Restore.Name, "velero", 94), d.Restore,
		}}
	j := corootPrometheusReplayJournalState{Attempt: a}
	assets, err := corootPrometheusOffsiteAssets(r.Run, r.Archive, "docker.io/velero/velero@sha256:"+strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	restore := maps.Clone(assets.restore)
	meta := maps.Clone(valueObject(restore, "metadata"))
	meta["uid"], meta["resourceVersion"] = d.Restore.UID, "10"
	restore["metadata"] = meta
	spec := maps.Clone(valueObject(restore, "spec"))
	restore["spec"] = spec
	if !corootPrometheusOffsiteRestoreMatches(restore, assets.restore, d.Restore, r.Run) {
		t.Fatal("the freshly created exact Restore was rejected before controller defaulting")
	}
	restore["status"] = object{"phase": "PartiallyFailed"}
	if corootPrometheusOffsiteRestoreMatches(restore, assets.restore, d.Restore, r.Run) {
		t.Fatal("an already started Restore omitted the published controller defaults")
	}
	spec["excludedResources"] = append(slices.Clone(spec["excludedResources"].([]any)), "nodes", "events", "events.events.k8s.io",
		"backups.velero.io", "restores.velero.io", "resticrepositories.velero.io", "csinodes.storage.k8s.io",
		"volumeattachments.storage.k8s.io", "backuprepositories.velero.io")
	transfer := object{"apiVersion": "velero.io/v1", "kind": "PodVolumeRestore", "metadata": object{
		"name": d.Transfer.Name, "namespace": "velero", "uid": d.Transfer.UID, "resourceVersion": "2",
		"labels": object{"velero.io/restore-name": d.Restore.Name, "velero.io/restore-uid": d.Restore.UID,
			"velero.io/pvc-uid": d.Claim.UID},
		"ownerReferences": []any{object{"apiVersion": "velero.io/v1", "kind": "Restore", "controller": true,
			"name": d.Restore.Name, "uid": d.Restore.UID}},
	}, "spec": object{"pod": object{"name": d.Pod.Name, "namespace": d.Pod.Namespace},
		"volume": "data", "snapshotID": r.Archive.Backup.Snapshot}, "status": object{"phase": "Failed"}}
	check := func() error {
		return checkCorootPrometheusReplayTransfersStopped(j, restore, assets.restore, d.Restore, []object{transfer})
	}
	if err := check(); err != nil {
		t.Fatalf("the exact terminal transfer must be recoverable: %v", err)
	}
	valueObject(transfer, "status")["phase"] = "InProgress"
	if check() == nil {
		t.Fatal("in-progress transfer admitted")
	}
	valueObject(transfer, "status")["phase"] = "Failed"
	valueObject(transfer, "spec")["snapshotID"] = strings.Repeat("b", 32)
	if check() == nil {
		t.Fatal("a different backup snapshot admitted")
	}
	name := "pvc-" + d.Claim.UID
	retire := corootPrometheusReplayRetirement{Pod: d.Pod, PV: id(name, "", 95), Volume: id(name, "longhorn-system", 96)}
	if !retire.valid(a) {
		t.Fatal("exact scratch retirement rejected")
	}
	retire.PV.UID = r.Original.Volume.PVUID
	if retire.valid(a) {
		t.Fatal("the source PV identity was accepted as scratch")
	}
}

func TestCorootPrometheusOffsiteRecoveryCanRetireAnUnscheduledReader(t *testing.T) {
	r := prometheusReplayRecordFixture()
	d := r.Recovered
	assets, err := corootPrometheusOffsiteAssets(r.Run, r.Archive, "docker.io/velero/velero@sha256:"+strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	claim := maps.Clone(assets.claim)
	metadata := maps.Clone(valueObject(assets.claim, "metadata"))
	metadata["uid"], metadata["resourceVersion"] = d.Claim.UID, "13"
	claim["metadata"], claim["status"] = metadata, object{"phase": "Pending"}
	reader := object{"spec": object{}, "status": object{"phase": "Pending"}}
	if !prometheusUnprovisionedReplayScratch(claim, assets.claim, d.Claim, reader) {
		t.Fatal("the already verified unscheduled reader blocked pending-claim recovery")
	}
	valueObject(reader, "spec")["nodeName"] = "prod-worker-1"
	if prometheusUnprovisionedReplayScratch(claim, assets.claim, d.Claim, reader) {
		t.Fatal("a scheduled reader was accepted as unprovisioned")
	}
	delete(valueObject(reader, "spec"), "nodeName")
	metadata["annotations"] = object{"volume.kubernetes.io/selected-node": "prod-worker-1"}
	if prometheusUnprovisionedReplayScratch(claim, assets.claim, d.Claim, reader) {
		t.Fatal("storage selected for provisioning was accepted as unprovisioned")
	}
	if prometheusUnprovisionedReplayScratch(nil, assets.claim, d.Claim, reader) {
		t.Fatal("a reader without its journaled claim was accepted")
	}
}
