package main

import (
	"encoding/json"
	"testing"
)

func TestOpenBaoAuditOriginalReadOnlyPlanPreservesExactRetainedPV(t *testing.T) {
	stateful, pods, claims, pvs, attachments := openBaoProviderStorageFixture()
	original, err := bindOpenBaoProviderStorage("openbao-1", stateful, pods, claims, pvs, attachments)
	if err != nil {
		t.Fatal(err)
	}
	disk := original.Disks[1]
	pv := pvs[1]
	valueObject(pv, "status")["phase"] = "Released"
	valueObject(pv, "spec", "csi")["fsType"] = "ext4"
	const run = "12345678901"
	const namespace = openBaoAuditRestoreNamespacePrefix + run
	claimRef := valueObject(pv, "spec", "claimRef")
	claimRef["resourceVersion"] = "22"
	canonical, err := json.Marshal(claimRef)
	if err != nil {
		t.Fatal(err)
	}
	source := openBaoAuditOriginal{Disk: disk, ClaimReference: string(canonical)}
	scratch, err := openBaoAuditOriginalClaimAsset(run, source)
	if err != nil {
		t.Fatal(err)
	}
	metadata := valueObject(scratch, "metadata")
	metadata["uid"], metadata["resourceVersion"] = "9e3758c3-272e-4e31-b82d-eb9cfdff90a0", "21"
	scratch["status"] = object{"phase": "Pending"}
	initial, err := openBaoAuditOriginalMountChanges(source, pv, scratch, namespace)
	if err != nil || len(initial) != 4 {
		t.Fatalf("the exact original must have a scoped read-only rebind: %v", err)
	}
	changes := map[string]object{}
	for _, entry := range initial {
		changes[text(entry, "path")] = entry
	}
	if text(changes["/spec/claimRef"], "value", "uid") != text(scratch, "metadata", "uid") ||
		text(changes["/spec/mountOptions"], "op") != "add" {
		t.Fatal("no exact claim or mount option proof")
	}
	options, _ := value(changes["/spec/mountOptions"], "value").([]any)
	if len(options) != 2 || options[0] != "ro" || options[1] != "noload" {
		t.Fatal("the old filesystem can only be mounted read-only and without journal replay")
	}
	interrupted := openBaoAuditReplayRecord{Run: run, Evidence: openBaoAuditReplaySource{Original: source},
		Assets: openBaoAuditReplayAssets{"original-claim": benchmarkIdentity(scratch)}, OriginalRebind: true}
	if needed, err := openBaoAuditRecoveryNeedsHandback(interrupted, pv); err != nil || needed {
		t.Fatal("an intent alone made the recovery think the original claim had moved")
	}
	claimRef["resourceVersion"] = "23"
	if _, err := openBaoAuditOriginalMountChanges(source, pv, scratch, namespace); err == nil {
		t.Fatal("the original claim reference no longer matches the saved custody")
	}
	claimRef["resourceVersion"] = "22"
	valueObject(scratch, "metadata", "labels")[openBaoAuditRestoreOwner] = "99999999999"
	if _, err := openBaoAuditOriginalMountChanges(source, pv, scratch, namespace); err == nil {
		t.Fatal("a foreign temporary claim was accepted")
	}
	valueObject(scratch, "metadata", "labels")[openBaoAuditRestoreOwner] = run
	valueObject(scratch, "spec")["volumeName"] = "another-pv"
	if _, err := openBaoAuditOriginalMountChanges(source, pv, scratch, namespace); err == nil {
		t.Fatal("a foreign prebinding was accepted")
	}
	valueObject(scratch, "spec")["volumeName"] = disk.PV.Name
	valueObject(pv, "spec")["mountOptions"] = []any{"rw"}
	if _, err := openBaoAuditOriginalMountChanges(source, pv, scratch, namespace); err == nil {
		t.Fatal("unexpected old mount options were replaced")
	}
	valueObject(pv, "spec")["claimRef"] = changes["/spec/claimRef"]["value"]
	valueObject(pv, "spec")["mountOptions"] = options
	if needed, err := openBaoAuditRecoveryNeedsHandback(interrupted, pv); err != nil || !needed {
		t.Fatal("an interrupted rebind lost custody of its own temporary claim")
	}
	interrupted.OriginalReturned = true
	if _, err := openBaoAuditRecoveryNeedsHandback(interrupted, pv); err == nil {
		t.Fatal("an unexpected new attachment was accepted after handback")
	}
	release, err := openBaoAuditOriginalHandbackChanges(source, pv, benchmarkIdentity(scratch))
	if err != nil || len(release) != 5 || text(release[3], "value", "uid") != disk.PVC.UID ||
		text(release[3], "value", "resourceVersion") != "22" ||
		text(release[4], "path") != "/spec/mountOptions" || text(release[4], "op") != "remove" {
		t.Fatalf("the original claim custody and mount options must be restored: %v", err)
	}
	valueObject(pv, "status")["phase"] = "Bound"
	if _, err := openBaoAuditOriginalHandbackChanges(source, pv, benchmarkIdentity(scratch)); err == nil {
		t.Fatal("an attached or still-bound proof source cannot be handed back")
	}
}
