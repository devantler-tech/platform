package main

import (
	"reflect"
	"strings"
	"testing"
)

func TestOpenBaoAuditCompareUsesTwoReadOnlyClaimsAndNoCredential(t *testing.T) {
	pod, err := openBaoAuditComparePod("12345678901")
	if err != nil {
		t.Fatal(err)
	}
	spec := valueObject(pod, "spec")
	if text(pod, "metadata", "namespace") != "openbao-audit-restore-12345678901" ||
		value(spec, "automountServiceAccountToken") != false || value(spec, "enableServiceLinks") != false ||
		value(spec, "securityContext", "fsGroup") != nil || value(spec, "securityContext", "fsGroupChangePolicy") != nil ||
		value(spec, "initContainers") != nil {
		t.Fatal("the audit comparator has a credential or could change ownership of the evidence")
	}
	if text(spec, "nodeSelector", "platform.devantler.tech/baseline-worker") != "true" {
		t.Fatal("the retained provider disk was allowed on an autoscaled worker")
	}
	restore := openBaoAuditRestorePodSpec(openBaoCopyImage)
	if value(spec, "affinity", "nodeAffinity") == nil || !reflect.DeepEqual(spec["affinity"], restore["affinity"]) ||
		text(restore, "securityContext", "fsGroupChangePolicy") != "OnRootMismatch" {
		t.Fatal("the desired readers do not declare the production admission defaults")
	}
	if !reflect.DeepEqual(value(spec, "volumes"), []any{
		object{"name": "original", "persistentVolumeClaim": object{"claimName": "original-audit", "readOnly": true}},
		object{"name": "restored", "persistentVolumeClaim": object{"claimName": "restored-audit", "readOnly": true}},
	}) {
		t.Fatal("the audit comparator does not use the exact two read-only claims")
	}
	containers, ok := value(spec, "containers").([]any)
	if !ok || len(containers) != 1 {
		t.Fatal("the audit comparator must have exactly one container")
	}
	reader := containers[0].(object)
	if !reflect.DeepEqual(value(reader, "volumeMounts"), []any{
		object{"name": "original", "mountPath": "/audit-original", "readOnly": true},
		object{"name": "restored", "mountPath": "/audit-restored", "readOnly": true},
	}) {
		t.Fatal("the audit comparator mounts can write or point at a different source")
	}
	command, ok := value(reader, "command").([]any)
	if !ok || len(command) != 3 || command[0] != "bash" || command[1] != "-ec" ||
		!strings.HasSuffix(command[2].(string), "\nverify_openbao_audit_replay\nexec sleep 3600") ||
		text(reader, "image") != openBaoCopyImage {
		t.Fatal("the audit comparator does not run the pinned verifier")
	}
	if _, err := openBaoAuditComparePod("012345678901"); err == nil {
		t.Fatal("a foreign recovery namespace was permitted")
	}
}
