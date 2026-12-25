package main

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func prometheusReplayRecordFixture() corootPrometheusReplayRecord {
	start := time.Date(2026, 12, 12, 18, 30, 0, 0, time.UTC)
	resource := func(name, namespace string, id int) benchmarkResource {
		return benchmarkResource{Name: name, Namespace: namespace, UID: prometheusTestIdentity("", id).UID}
	}
	original := corootPrometheusSource{
		Owner: prometheusTestIdentity("coroot", 63), Deployment: prometheusTestIdentity(corootPrometheusDeployment, 64),
		Replica:              prometheusTestIdentity(corootPrometheusDeployment+"-696cfbb9d5", 65),
		Pod:                  prometheusTestIdentity(corootPrometheusDeployment+"-696cfbb9d5-sr99l", 66),
		Attachment:           resource("provider-attachment", "", 67),
		DeploymentGeneration: 3, Node: "prod-worker-1", Container: "containerd://" + strings.Repeat("b", 64),
		StartedAt: start.Format(time.RFC3339Nano),
		Volume: providerVolumeClaim{Namespace: corootPrometheusNamespace, Claim: corootPrometheusClaim,
			ClaimUID: prometheusTestIdentity("", 68).UID, PV: "original-pv", PVUID: prometheusTestIdentity("", 69).UID},
	}
	const run = "49001020307"
	ns := corootPrometheusReplayPrefix + run
	archive := corootPrometheusOffsiteArchive{
		Claim: benchmarkResource{Name: corootPrometheusClaim, Namespace: corootPrometheusNamespace, UID: original.Volume.ClaimUID},
		Pod:   original.Pod, Started: start.Add(20 * time.Minute), Completed: start.Add(30 * time.Minute),
		History: corootPrometheusHistory{Time: start.Add(20*time.Minute - corootPrometheusOffsiteSampleLag).Unix(), Series: 2, Samples: 21, Digest: strings.Repeat("a", 64)},
		Backup: rustFSBackupReceipt{
			Parent: resource("schedule", "velero", 71), Transfer: resource("backup-transfer", "velero", 72),
			Repository: resource("offsite", "velero", 73), Location: resource("default", "velero", 74),
			RepositorySpec: strings.Repeat("b", 64), LocationSpec: strings.Repeat("c", 64),
			Snapshot: strings.Repeat("d", 32), Bytes: 7 * recoveryGiB,
		},
	}
	data := corootPrometheusOffsiteData{
		Restore: resource(ns, "velero", 75), Transfer: resource("download", "velero", 76),
		Pod: resource(original.Pod.Name, ns, 77), Claim: resource(corootPrometheusReplayClaim, ns, 78),
		PV: resource("recovery-pv", "", 79), Volume: resource("recovery-pv", "longhorn-system", 80),
		Attachment: resource("scratch-attachment", "", 81), Process: "containerd://" + strings.Repeat("e", 64),
	}
	return corootPrometheusReplayRecord{Run: run, Source: strings.Repeat("8", 40), Phase: "scratch-retired",
		Original: original, Archive: archive, Recovered: data, VerifiedAt: start.Add(32 * time.Minute).Unix()}
}

func prometheusTestIdentity(name string, id int) benchmarkResource {
	return benchmarkResource{Name: name, Namespace: corootPrometheusNamespace,
		UID: fmt.Sprintf("55000000-0000-0000-0000-%012d", id)}
}

func TestCorootPrometheusReplayCheckpointBindsDisjointDataAndExactSampleEvidence(t *testing.T) {
	record := prometheusReplayRecordFixture()
	raw, err := record.payload()
	if err != nil {
		t.Fatal(err)
	}
	cm := object{"apiVersion": "v1", "kind": "ConfigMap", "metadata": object{
		"name": corootPrometheusReplayJournalPrefix + record.Run, "namespace": "longhorn-system", "resourceVersion": "3",
		"uid": prometheusTestIdentity("", 82).UID, "annotations": object{corootPrometheusReplayOwner: record.Run + ":" + record.Source},
	}, "data": object{"record": raw}}
	got, digest, err := readCorootPrometheusReplayRecord(cm)
	if err != nil || got != record || !retentionDigest.MatchString(digest) {
		t.Fatalf("the canonical replay checkpoint was rejected: %v", err)
	}
	valueObject(cm, "data")["record"] = strings.TrimSuffix(raw, "}") + `,"Run":"` + record.Run + `"}`
	if _, _, err := readCorootPrometheusReplayRecord(cm); err == nil {
		t.Fatal("duplicate checkpoint field was accepted")
	}
	for _, invalid := range []struct {
		name   string
		mutate func(*corootPrometheusReplayRecord)
	}{
		{"original physical volume", func(r *corootPrometheusReplayRecord) { r.Recovered.Volume.UID = r.Original.Volume.PVUID }},
		{"original process", func(r *corootPrometheusReplayRecord) { r.Recovered.Process = r.Original.Container }},
		{"sample window after the archive", func(r *corootPrometheusReplayRecord) { r.Archive.History.Time = r.VerifiedAt }},
		{"observation before the archive", func(r *corootPrometheusReplayRecord) { r.VerifiedAt = r.Archive.History.Time }},
	} {
		t.Run(invalid.name, func(t *testing.T) {
			changed := record
			invalid.mutate(&changed)
			if _, err := changed.payload(); err == nil {
				t.Fatal("checkpoint accepted invalid recovery evidence")
			}
		})
	}
}

func TestCorootPrometheusOffsiteRestoreAcceptsOnlyTheExactKopiaDownload(t *testing.T) {
	r := prometheusReplayRecordFixture()
	d := r.Recovered
	meta := func(id benchmarkResource) object {
		return object{"name": id.Name, "namespace": id.Namespace, "uid": id.UID, "resourceVersion": "5"}
	}
	phase := func() object {
		return object{"phase": "Completed", "completionTimestamp": r.Archive.Completed.Format(time.RFC3339)}
	}
	restore := object{"apiVersion": "velero.io/v1", "kind": "Restore", "metadata": meta(d.Restore), "status": phase()}
	size := float64(r.Archive.Backup.Bytes)
	transfer := object{"apiVersion": "velero.io/v1", "kind": "PodVolumeRestore", "metadata": meta(d.Transfer), "status": phase(),
		"spec": object{"pod": object{"kind": "Pod", "namespace": d.Pod.Namespace, "name": d.Pod.Name, "uid": d.Pod.UID},
			"sourceNamespace": corootPrometheusNamespace, "volume": "data", "backupStorageLocation": "default",
			"uploaderType": "kopia", "snapshotID": r.Archive.Backup.Snapshot, "snapshotSize": size}}
	metadata := valueObject(transfer, "metadata")
	metadata["labels"] = object{"velero.io/restore-name": d.Restore.Name, "velero.io/restore-uid": d.Restore.UID,
		"velero.io/pod-uid": d.Pod.UID, "velero.io/pvc-uid": d.Claim.UID}
	metadata["ownerReferences"] = []any{object{"apiVersion": "velero.io/v1", "kind": "Restore",
		"name": d.Restore.Name, "uid": d.Restore.UID, "controller": true}}
	valueObject(transfer, "status")["progress"] = object{"bytesDone": size, "totalBytes": size}
	match := func(transfers []object) (benchmarkResource, error) {
		return qualifyCorootPrometheusOffsiteTransfer(restore, d.Pod, d.Claim, r.Archive, transfers)
	}
	if got, err := match([]object{transfer}); err != nil || got != d.Transfer {
		t.Fatalf("exact Prometheus restore was rejected: %v", err)
	}
	valueObject(transfer, "spec")["snapshotID"] = strings.Repeat("9", 32)
	if _, err := match([]object{transfer}); err == nil {
		t.Fatal("accepted a download from a different snapshot")
	}
	valueObject(transfer, "spec")["snapshotID"] = r.Archive.Backup.Snapshot
	alias := object{"apiVersion": "velero.io/v1", "kind": "PodVolumeRestore", "metadata": meta(d.Transfer)}
	valueObject(alias, "metadata")["name"] = "stray-download"
	valueObject(alias, "metadata")["uid"] = prometheusTestIdentity("", 83).UID
	valueObject(alias, "metadata")["labels"] = object{"velero.io/pvc-uid": d.Claim.UID}
	if _, err := match([]object{transfer, alias}); err == nil {
		t.Fatal("accepted a second transfer targeting the scratch claim")
	}
}
