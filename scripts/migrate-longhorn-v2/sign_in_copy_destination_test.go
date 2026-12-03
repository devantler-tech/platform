package main

import "testing"

func TestSignInCopyRejectsTerminatingDestinationStorage(t *testing.T) {
	record := signInCopyRecord{
		Target: benchmarkResource{Name: signInCopyTarget, Namespace: signInCopyNamespace, UID: "2357ea22-834a-46f2-ad2b-285f7d5513e6"},
		PV:     benchmarkResource{Name: "pvc-test", UID: "1c2d714e-dbfb-4b13-9248-e6146113f593"},
		Volume: benchmarkResource{Name: "pvc-test", Namespace: "longhorn-system", UID: "e71a9d8b-7141-4a56-b3d9-0ef6c21040e5"},
	}
	pv := object{
		"apiVersion": "v1", "kind": "PersistentVolume",
		"metadata": object{"name": record.PV.Name, "uid": record.PV.UID, "resourceVersion": "17"},
		"spec": object{
			"persistentVolumeReclaimPolicy": "Retain", "storageClassName": "longhorn-v2",
			"claimRef": object{"name": record.Target.Name, "namespace": record.Target.Namespace, "uid": record.Target.UID},
			"csi":      object{"driver": "driver.longhorn.io", "volumeHandle": record.Volume.Name},
			"capacity": object{"storage": signInCopySize},
		},
		"status": object{"phase": "Bound"},
	}
	volume := object{
		"apiVersion": "longhorn.io/v1beta2", "kind": "Volume",
		"metadata": object{"name": record.Volume.Name, "namespace": record.Volume.Namespace, "uid": record.Volume.UID,
			"resourceVersion": "18"},
		"spec": object{"dataEngine": "v2", "size": signInCopyBytes}, "status": object{"state": "detached"},
	}
	if !matchesDetachedSignInStorage(pv, volume, record) {
		t.Fatal("refused the retained and detached destination")
	}
	for _, entry := range []object{pv, volume} {
		valueObject(entry, "metadata")["deletionTimestamp"] = "2026-12-03T03:00:00Z"
		if matchesDetachedSignInStorage(pv, volume, record) {
			t.Fatal("accepted a terminating destination")
		}
		delete(valueObject(entry, "metadata"), "deletionTimestamp")
	}
}
