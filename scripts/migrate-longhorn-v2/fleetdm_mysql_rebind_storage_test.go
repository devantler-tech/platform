package main

import "testing"

func TestFleetDMRetainedOriginalRequiresProviderDetach(t *testing.T) {
	original := fleetDMRetainedClaim{
		identity: benchmarkResource{Name: fleetDMMySQLClaim, Namespace: fleetDMNamespace},
		pv:       benchmarkResource{Name: "original-fleet-pv"},
		class:    "hcloud", driver: hetznerCSIDriver, handle: "192837",
	}
	for _, drift := range []string{"", "deprecated-only", "attached", "wrong-size", "wrong-provider-disk", "wrong-claim"} {
		t.Run(drift, func(t *testing.T) {
			disk := object{"id": float64(192837), "size": float64(20), "status": "available", "assignee": nil, "server": nil,
				"linux_device": "/dev/disk/by-id/scsi-0HC_Volume_192837",
				"labels": object{"managed-by": "csi-driver", "pv-name": original.pv.Name,
					"pvc-name": original.identity.Name, "pvc-namespace": fleetDMNamespace}}
			switch drift {
			case "deprecated-only":
				delete(disk, "assignee")
			case "attached":
				disk["assignee"] = object{"type": "server", "id": float64(11)}
			case "wrong-size":
				disk["size"] = float64(10)
			case "wrong-provider-disk":
				disk["id"] = float64(192838)
			case "wrong-claim":
				valueObject(disk, "labels")["pvc-name"] = "different-claim"
			}
			if original.matchesDetachedProvider(disk) != (drift == "") {
				t.Fatal("the retained provider disk was not bound to its exact detached identity")
			}
		})
	}
}

func TestFleetDMRebindRejectsAliasedVolumeHandle(t *testing.T) {
	original := fleetDMRetainedClaim{
		pv:    benchmarkResource{Name: "original-fleet-pv", UID: "original-pv-uid"},
		class: "hcloud", driver: hetznerCSIDriver, handle: "192837",
	}
	pv := func(name, uid, handle string) object {
		return object{"metadata": object{"name": name, "uid": uid}, "spec": object{
			"csi": object{"driver": hetznerCSIDriver, "volumeHandle": handle},
		}}
	}
	exact := pv(original.pv.Name, original.pv.UID, original.handle)
	if _, err := original.uniquePV([]object{exact, pv("unrelated", "unrelated-uid", "55")}); err != nil {
		t.Fatal(err)
	}
	for _, inputs := range [][]object{
		{exact, pv("alias", "alias-uid", original.handle)},
		{pv(original.pv.Name, "different-uid", original.handle)},
		{pv(original.pv.Name, original.pv.UID, "55")},
		{pv("unrelated", "unrelated-uid", "55")},
	} {
		if _, err := original.uniquePV(inputs); err == nil {
			t.Fatal("the rebind accepted an ambiguous or replaced volume")
		}
	}
}
