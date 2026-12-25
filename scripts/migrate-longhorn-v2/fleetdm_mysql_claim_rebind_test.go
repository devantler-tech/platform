package main

import (
	"strings"
	"testing"
)

func TestFleetDMClaimRebindPreservesTheOriginalAndPrebindsTheDestination(t *testing.T) {
	for _, drift := range []string{"", "working controller", "stale controller", "held terminated replica", "live Helm reconciliation", "wrong original claim",
		"deleted original disk", "different stage", "mounted destination", "wrong replacement volume", "foreign replacement UID"} {
		t.Run(drift, func(t *testing.T) {
			originalID := benchmarkResource{Name: fleetDMMySQLClaim, Namespace: fleetDMNamespace, UID: "10000000-0000-0000-0000-000000000001"}
			controller := benchmarkResource{Name: fleetDMMySQLController, Namespace: fleetDMNamespace, UID: "10000000-0000-0000-0000-000000000002"}
			release := benchmarkResource{Name: fleetDMNamespace, Namespace: fleetDMNamespace, UID: "10000000-0000-0000-0000-000000000003"}
			stage := benchmarkResource{Name: fleetDMStageClaimStem + "7100001", Namespace: fleetDMNamespace, UID: "10000000-0000-0000-0000-000000000004"}
			sourcePV := benchmarkResource{Name: "source-pv", UID: "10000000-0000-0000-0000-000000000005"}
			v2PV := benchmarkResource{Name: "pvc-" + stage.UID, UID: "10000000-0000-0000-0000-000000000006"}
			volume := benchmarkResource{Name: v2PV.Name, Namespace: "longhorn-system", UID: "10000000-0000-0000-0000-000000000007"}
			native := func(id benchmarkResource, api, kind string) object {
				return object{"apiVersion": api, "kind": kind, "metadata": object{
					"name": id.Name, "namespace": id.Namespace, "uid": id.UID, "resourceVersion": "23",
				}}
			}
			pv := func(id, claim benchmarkResource, class, driver, handle string) object {
				out := native(id, "v1", "PersistentVolume")
				out["spec"] = object{"capacity": object{"storage": "20Gi"}, "volumeMode": "Filesystem",
					"accessModes": []any{"ReadWriteOnce"}, "storageClassName": class, "persistentVolumeReclaimPolicy": "Retain",
					"csi": object{"driver": driver, "volumeHandle": handle}, "claimRef": object{
						"name": claim.Name, "namespace": claim.Namespace, "uid": claim.UID,
					}}
				out["status"] = object{"phase": "Released"}
				return out
			}
			binding := fleetDMClaimRebind{
				Source: fleetDMMySQLSource{Controller: controller, HelmRelease: release, Revision: "fleetdm-mysql-a1", Generation: 9,
					Volume: providerVolumeClaim{Namespace: originalID.Namespace, Claim: originalID.Name, ClaimUID: originalID.UID,
						PV: sourcePV.Name, PVUID: sourcePV.UID, Handle: "192837", RequestedBytes: 20 * recoveryGiB}},
				Stage: fleetDMStageRecord{Run: "7100001", Source: strings.Repeat("a", 40), Claim: stage, PV: v2PV, Volume: volume,
					Phase: "staged-detached"},
			}
			helm := native(release, "helm.toolkit.fluxcd.io/v2", "HelmRelease")
			helm["spec"] = object{"suspend": true}
			sts := native(controller, "apps/v1", "StatefulSet")
			valueObject(sts, "metadata")["generation"] = float64(10)
			sts["spec"] = object{"replicas": float64(0), "persistentVolumeClaimRetentionPolicy": object{"whenScaled": "Retain", "whenDeleted": "Retain"}}
			sts["status"] = object{"replicas": float64(0), "observedGeneration": float64(10),
				"currentRevision": binding.Source.Revision, "updateRevision": binding.Source.Revision}
			old := pv(sourcePV, originalID, "hcloud", hetznerCSIDriver, "192837")
			dest := pv(v2PV, stage, "longhorn-v2", "driver.longhorn.io", volume.Name)
			lh := native(volume, "longhorn.io/v1beta2", "Volume")
			lh["spec"] = object{"dataEngine": "v2", "size": fleetDMStageBytes, "numberOfReplicas": float64(3)}
			lh["status"] = object{"state": "detached"}
			switch drift {
			case "working controller":
				valueObject(sts, "spec")["replicas"] = float64(1)
			case "stale controller":
				valueObject(sts, "status")["observedGeneration"] = float64(9)
			case "held terminated replica":
				valueObject(sts, "status")["replicas"] = float64(1)
				if !fleetDMOriginalRestartControllerReady(fleetDMCutoverRecord{Phase: "stop-requested"}, binding, helm, sts) ||
					binding.controllerStopped(helm, sts) {
					t.Fatal("only early original recovery may proceed while the terminated Pod is held")
				}
			case "live Helm reconciliation":
				valueObject(helm, "spec")["suspend"] = false
			case "wrong original claim":
				valueObject(old, "spec", "claimRef")["namespace"] = "default"
			case "deleted original disk":
				valueObject(old, "spec")["persistentVolumeReclaimPolicy"] = "Delete"
			case "different stage":
				valueObject(dest, "spec", "claimRef")["uid"] = originalID.UID
			case "mounted destination":
				valueObject(lh, "status")["currentNodeID"] = "worker"
			}
			replacement, err := binding.replacementClaim(helm, sts, old, dest, lh)
			if drift != "" && drift != "wrong replacement volume" && drift != "foreign replacement UID" {
				if err == nil {
					t.Fatal("unsafe original or destination admitted")
				}
				return
			}
			if err != nil || text(replacement, "spec", "volumeName") != v2PV.Name {
				t.Fatalf("the exact destination did not produce the replacement: %v", err)
			}
			meta := valueObject(replacement, "metadata")
			meta["uid"], meta["resourceVersion"] = "10000000-0000-0000-0000-000000000008", "24"
			replacement["status"] = object{"phase": "Pending"}
			switch drift {
			case "wrong replacement volume":
				valueObject(replacement, "spec")["volumeName"] = sourcePV.Name
			case "foreign replacement UID":
				meta["uid"] = originalID.UID
			}
			patch, err := binding.rebindChanges(helm, sts, old, dest, lh, replacement)
			if (err == nil) != (drift == "") {
				t.Fatalf("unexpected rebind result: %v", err)
			}
			if drift == "" && (len(patch) != 3 || text(patch[2], "value", "name") != originalID.Name ||
				text(patch[2], "value", "uid") != text(replacement, "metadata", "uid") ||
				text(old, "spec", "claimRef", "uid") != originalID.UID) {
				t.Fatal("the patch did not isolate the destination claimRef")
			}
		})
	}
}
