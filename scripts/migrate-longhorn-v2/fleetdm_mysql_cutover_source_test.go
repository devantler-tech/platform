package main

import (
	"strings"
	"testing"
)

func TestFleetDMCompletedStageBindsTheOriginalSource(t *testing.T) {
	stage, original := fleetDMStageCutoverFixture()
	for _, drift := range []string{"", "attachment remains", "source moved", "source identity changed", "alias of the source", "foreign source claim"} {
		t.Run(drift, func(t *testing.T) {
			currentStage, currentSource, confirmation := stage, original, stage.Confirmation
			switch drift {
			case "attachment remains":
				currentStage.Phase = "reservation-verified"
			case "source moved":
				currentSource.Node = "prod-worker-2"
			case "source identity changed":
				confirmation = strings.Repeat("c", 64)
			case "alias of the source":
				currentSource.Volume.PVUID = currentStage.PV.UID
			case "foreign source claim":
				currentSource.Volume.Claim = "unrelated"
			}
			if currentStage.matchesCutoverSource(currentSource, confirmation) != (drift == "") {
				t.Fatal("unexpected admission for the bound source and completed reservation")
			}
		})
	}
}

func fleetDMStageCutoverFixture() (fleetDMStageRecord, fleetDMMySQLSource) {
	run, source := "7100001", strings.Repeat("a", 40)
	stage := fleetDMStageRecord{
		Run: run, Source: source, AttemptRun: run, AttemptSource: source,
		Confirmation: strings.Repeat("b", 64), Node: "prod-worker-1", Phase: "staged-detached", ProbeRun: run,
		Claim: benchmarkResource{
			Namespace: fleetDMNamespace, Name: fleetDMStageClaimStem + run, UID: "10000000-0000-0000-0000-000000000001",
		},
		Probe: benchmarkResource{
			Namespace: fleetDMNamespace, Name: fleetDMStageProbeStem + run, UID: "10000000-0000-0000-0000-000000000002",
		},
		PV: benchmarkResource{
			Name: "pvc-10000000-0000-0000-0000-000000000001", UID: "10000000-0000-0000-0000-000000000003",
		},
		Volume: benchmarkResource{
			Namespace: "longhorn-system", Name: "pvc-10000000-0000-0000-0000-000000000001", UID: "10000000-0000-0000-0000-000000000004",
		},
	}
	original := fleetDMMySQLSource{
		Node: stage.Node,
		HelmRelease: benchmarkResource{
			Name: fleetDMNamespace, Namespace: fleetDMNamespace, UID: "10000000-0000-0000-0000-000000000007",
		},
		Controller: benchmarkResource{
			Name: fleetDMMySQLController, Namespace: fleetDMNamespace, UID: "10000000-0000-0000-0000-000000000008",
		},
		Pod: benchmarkResource{
			Name: fleetDMMySQLPod, Namespace: fleetDMNamespace, UID: "10000000-0000-0000-0000-000000000009",
		},
		Volume: providerVolumeClaim{
			Namespace: fleetDMNamespace, Claim: fleetDMMySQLClaim, ClaimUID: "10000000-0000-0000-0000-000000000005",
			PV: "source-pv", PVUID: "10000000-0000-0000-0000-000000000006", RequestedBytes: 20 * recoveryGiB,
		},
	}
	return stage, original
}
