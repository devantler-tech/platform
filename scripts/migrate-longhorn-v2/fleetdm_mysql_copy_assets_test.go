package main

import (
	"strings"
	"testing"
)

func TestFleetDMCopyResourcesFreezeBothClaimsAndTheSourceMount(t *testing.T) {
	stage, original := fleetDMStageCutoverFixture()
	original.StartedAt = "2026-12-03T20:00:00Z"
	record := fleetDMCutoverRecord{Run: "7100002", Source: strings.Repeat("a", 40), AttemptRun: "7100002",
		AttemptSource: strings.Repeat("a", 40), Phase: "stop-verified",
		Witness: fleetDMMySQLCutoverSource{Original: original, Stage: stage, MySQLIdentity: strings.Repeat("c", 64), Journal: benchmarkResource{
			Name: fleetDMStageRecordName, Namespace: fleetDMCutoverJournalNamespace, UID: "10000000-0000-0000-0000-000000000010",
		}}, ShutdownRequested: "2026-12-03T21:00:00Z", ShutdownVerified: "2026-12-03T21:00:02Z",
	}
	gate := fleetDMMySQLCopyGate(record.Run, record.Source)
	pod := fleetDMMySQLCopyPod(record.Run, record.Source, stage.Node, stage.Claim.Name)
	if text(gate, "data", "state") != "hold" || value(pod, "spec", "automountServiceAccountToken") != false {
		t.Fatal("the offline copy could begin without a separate gate or could access Kubernetes")
	}
	if !matchStorageCopyVolumePodShape(pod, pod, fleetDMNamespace, fleetDMCopyOwner) {
		t.Fatal("the planned copy Pod does not match the reviewed storage Pod boundary")
	}
	volumes := value(pod, "spec", "volumes").([]any)
	originalVolume, destination, gateVolume := volumes[0].(object), volumes[1].(object), volumes[2].(object)
	if text(originalVolume, "persistentVolumeClaim", "claimName") != fleetDMMySQLClaim ||
		value(originalVolume, "persistentVolumeClaim", "readOnly") != true ||
		text(destination, "persistentVolumeClaim", "claimName") != stage.Claim.Name ||
		text(gateVolume, "configMap", "name") != text(gate, "metadata", "name") {
		t.Fatal("the copy Pod could mount an unintended claim or write to the original")
	}
	policy, err := fleetDMMySQLCopyFence(record, "verified-executor")
	if err != nil || len(valueObject(policy, "spec")) != 4 ||
		text(policy, "metadata", "annotations", fleetDMCopyOwner) != record.Run+":"+record.Source {
		t.Fatalf("the admission fence did not bind the exact copy operation: %v", err)
	}
	early := record
	early.Phase, early.ShutdownVerified = "stop-requested", ""
	if _, err := fleetDMMySQLCopyFence(early, "verified-executor"); err == nil {
		t.Fatal("the copy fence opened before original shutdown was verified")
	}
}

func TestFleetDMCopyResultRequiresTheExactCompletedInitContainer(t *testing.T) {
	for _, drift := range []string{"", "incomplete status", "different image", "checksum marker absent", "foreign output"} {
		t.Run(drift, func(t *testing.T) {
			terminated := object{"reason": "Completed", "exitCode": float64(0)}
			init := object{"name": "copy", "imageID": fleetDMMySQLImage, "state": object{"terminated": terminated}}
			pod := object{"status": object{"initContainerStatuses": []any{init}}}
			log := fleetDMCopyWaiting + "\n" + fleetDMCopyVerified + "\n"
			switch drift {
			case "incomplete status":
				terminated["exitCode"] = float64(1)
			case "different image":
				init["imageID"] = "mysql:latest"
			case "checksum marker absent":
				log = fleetDMCopyWaiting
			case "foreign output":
				log += fleetDMCopyVerified
			}
			if fleetDMVerifiedCopyResult(pod, []byte(log)) != (drift == "") {
				t.Fatal("unexpected proof of the completed offline copy")
			}
		})
	}
}
