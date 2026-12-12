package main

import "testing"

func TestAuditReplayPendingScratchRejectsAHiddenBackend(t *testing.T) {
	const run = "71234567890"
	const claimUID = "9d1f87cc-102d-4c85-8e38-99eda52de980"
	ns := openBaoAuditRestoreNamespacePrefix + run
	record := openBaoAuditReplayRecord{Run: run, Assets: openBaoAuditReplayAssets{
		"restore-claim": {Name: openBaoAuditRestoreClaim, Namespace: ns, UID: claimUID},
	}}
	for _, tt := range []struct {
		name         string
		pvs, volumes []object
		want         bool
	}{
		{name: "no scratch backend", want: true},
		{name: "unrelated volume", want: true, volumes: []object{{"metadata": object{"name": "unrelated"}}}},
		{name: "PV after the claim disappeared", pvs: []object{{"spec": object{"claimRef": object{"namespace": ns}}}}},
		{name: "backend without a current claim reference", volumes: []object{{"metadata": object{"name": "pvc-" + claimUID}}}},
		{name: "different PV name aliases the volume", pvs: []object{{"spec": object{"csi": object{"volumeHandle": "pvc-" + claimUID}}}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := openBaoAuditScratchHasNoBackend(record, tt.pvs, tt.volumes); got != tt.want {
				t.Fatalf("unexpected disposal qualification: %t", got)
			}
		})
	}
}
