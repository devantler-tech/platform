package main

import (
	"maps"
	"testing"
)

func TestCorootPrometheusArchiveRejectsDuplicateChildrenAndForeignIdentities(t *testing.T) {
	claim := prometheusTestIdentity(corootPrometheusClaim, 51)
	pod := prometheusTestIdentity(corootPrometheusDeployment+"-79b7-qbdts", 52)
	child := benchmarkResource{Name: "schedule-prometheus-a", Namespace: "velero", UID: prometheusTestIdentity("", 53).UID}
	parent := benchmarkResource{Name: "schedule-a", Namespace: "velero", UID: prometheusTestIdentity("", 54).UID}
	scope := corootPrometheusOffsiteArchive{Claim: claim, Pod: pod, Backup: rustFSBackupReceipt{Transfer: child, Parent: parent}}
	transfer := object{"metadata": object{"name": child.Name, "namespace": child.Namespace, "uid": child.UID,
		"labels":      object{"velero.io/backup-name": parent.Name, "velero.io/backup-uid": parent.UID, "velero.io/pvc-uid": claim.UID},
		"annotations": object{"velero.io/pvc-name": claim.Name}},
		"spec": object{"volume": "data", "pod": object{"kind": "Pod", "namespace": pod.Namespace, "name": pod.Name, "uid": pod.UID}},
	}
	if !uniquePrometheusBackupChild([]object{transfer}, scope) {
		t.Fatal("the sole exact archived claim and process did not qualify")
	}
	alias := maps.Clone(transfer)
	aliasMetadata := maps.Clone(valueObject(transfer, "metadata"))
	aliasMetadata["uid"] = prometheusTestIdentity("", 55).UID
	alias["metadata"] = aliasMetadata
	if uniquePrometheusBackupChild([]object{transfer, alias}, scope) {
		t.Fatal("a second transfer under the same archive was accepted")
	}
	if uniquePrometheusBackupChild([]object{alias}, scope) {
		t.Fatal("a transfer replacing the recorded identity was accepted")
	}
	valueObject(transfer, "spec", "pod")["uid"] = prometheusTestIdentity("", 56).UID
	if uniquePrometheusBackupChild([]object{transfer}, scope) {
		t.Fatal("the right claim transferred from the wrong process was accepted")
	}
}
