package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestAuditReplayJournalOnlyRecordsAssetsInOrder(t *testing.T) {
	const run = "71234567890"
	const member = "openbao-2"
	ns := openBaoAuditRestoreNamespacePrefix + run
	first := benchmarkResource{Name: ns, UID: "b286e4f7-51db-4bc1-aa4d-000000000001"}
	second := benchmarkResource{Name: ns, UID: "b286e4f7-51db-4bc1-aa4d-000000000002"}
	read := openBaoAuditReplayAssets{}
	if read.record(run, member, "namespace", first) == nil || len(read) != 0 {
		t.Fatal("the recovery namespace could be opened before its fence")
	}
	if err := read.record(run, member, "policy", first); err != nil {
		t.Fatal(err)
	}
	if read.record(run, member, "binding", first) == nil || read.record(run, member, "policy", second) == nil || len(read) != 1 {
		t.Fatal("an asset UID was reused or replaced")
	}
	foreign := benchmarkResource{Name: ns, Namespace: "foreign", UID: "b286e4f7-51db-4bc1-aa4d-000000000003"}
	if read.record(run, member, "binding", foreign) == nil || len(read) != 1 {
		t.Fatal("a foreign admission binding was accepted")
	}
	if err := read.record(run, member, "binding", second); err != nil {
		t.Fatal(err)
	}
	if read.valid(run, member) != nil {
		t.Fatal("a partial owned journal cannot be recovered")
	}
}

func TestAuditReplayJournalRejectsChangesToRetainedSourceCustody(t *testing.T) {
	record := openBaoAuditReplayRecordFixture(t)
	cm, err := record.manifest()
	if err != nil {
		t.Fatal(err)
	}
	meta := valueObject(cm, "metadata")
	meta["uid"], meta["resourceVersion"] = "4d1f87cc-102d-4c85-8e38-99eda52de980", "27"
	identity := benchmarkIdentity(cm)
	if _, err := readOpenBaoAuditReplayRecord(cm, identity); err != nil {
		t.Fatalf("the exact journal could not be read back: %v", err)
	}
	record.Evidence.Original.Disk.ProviderHandle = "999"
	changed, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	valueObject(cm, "data")["record"] = string(changed)
	if _, err := readOpenBaoAuditReplayRecord(cm, identity); err == nil {
		t.Fatal("an unrelated physical disk could take over the saved replay confirmation")
	}
}

func openBaoAuditReplayRecordFixture(t *testing.T) openBaoAuditReplayRecord {
	t.Helper()
	const run = "71234567890"
	const member = "openbao-1"
	stateful, pods, claims, pvs, attachments := openBaoProviderStorageFixture()
	bound, err := bindOpenBaoProviderStorage(member, stateful, pods, claims, pvs, attachments)
	if err != nil {
		t.Fatal(err)
	}
	claimRef, err := json.Marshal(valueObject(pvs[1], "spec", "claimRef"))
	if err != nil {
		t.Fatal(err)
	}
	evidence := openBaoAuditReplaySource{
		Original: openBaoAuditOriginal{Disk: bound.Disks[1], ClaimReference: string(claimRef)},
		Snapshot: openBaoAuditSnapshot{Pod: benchmarkResource{Name: member, Namespace: openBaoNamespace},
			Backup:      benchmarkResource{Name: "openbao-audit-" + member + "-71234567889", Namespace: "velero"},
			ParentPhase: "Completed", Bytes: recoveryGiB},
	}
	digest, err := evidence.confirmation()
	if err != nil {
		t.Fatal(err)
	}
	return openBaoAuditReplayRecord{Run: run, Source: strings.Repeat("a", 40), HelperDigest: strings.Repeat("b", 64),
		Confirmation: digest, Executor: "workflow-fixture", Evidence: evidence, Assets: openBaoAuditReplayAssets{}}
}
