package main

import "testing"

func TestFleetDMCopyOriginalRequiresTheExactRetainedProviderBinding(t *testing.T) {
	_, witness := fleetDMStageCutoverFixture()
	original := witness.Volume
	original.Handle, original.ClaimVersion, original.PVVersion = "12345", "17", "18"
	for _, drift := range []string{"", "wrong claim UID", "provider handle moved", "reclaim drift", "released original"} {
		t.Run(drift, func(t *testing.T) {
			claim := object{"apiVersion": "v1", "kind": "PersistentVolumeClaim",
				"metadata": object{"name": original.Claim, "namespace": fleetDMNamespace, "uid": original.ClaimUID, "resourceVersion": "29"},
				"spec": object{"storageClassName": "hcloud", "volumeName": original.PV, "volumeMode": "Filesystem",
					"accessModes": []any{"ReadWriteOnce"}, "resources": object{"requests": object{"storage": "20Gi"}}},
				"status": object{"phase": "Bound", "capacity": object{"storage": "20Gi"}},
			}
			pv := object{"apiVersion": "v1", "kind": "PersistentVolume",
				"metadata": object{"name": original.PV, "uid": original.PVUID, "resourceVersion": "30"},
				"spec": object{"storageClassName": "hcloud", "volumeMode": "Filesystem", "accessModes": []any{"ReadWriteOnce"},
					"persistentVolumeReclaimPolicy": "Retain", "capacity": object{"storage": "20Gi"},
					"csi":      object{"driver": hetznerCSIDriver, "volumeHandle": original.Handle},
					"claimRef": object{"namespace": fleetDMNamespace, "name": original.Claim, "uid": original.ClaimUID}},
				"status": object{"phase": "Bound"},
			}
			switch drift {
			case "wrong claim UID":
				valueObject(claim, "metadata")["uid"] = "10000000-0000-0000-0000-000000000022"
			case "provider handle moved":
				valueObject(pv, "spec", "csi")["volumeHandle"] = "12346"
			case "reclaim drift":
				valueObject(pv, "spec")["persistentVolumeReclaimPolicy"] = "Delete"
			case "released original":
				valueObject(pv, "status")["phase"] = "Released"
			}
			if fleetDMCopyOriginalBinding(original, claim, pv) != (drift == "") {
				t.Fatal("unexpected provider binding result before offline copy")
			}
		})
	}
}
