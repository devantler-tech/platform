package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestFleetDMStageReadbackBindsItsOwnNamespaceAndDetachedVolume(t *testing.T) {
	for _, failure := range []string{"", "foreign claim namespace", "reclaim changed", "PV not bound", "native ticket remains", "CSI attachment remains"} {
		t.Run(failure, func(t *testing.T) {
			run, source := "7100001", strings.Repeat("a", 40)
			claim := fleetDMStageClaim(run, source)
			metadata := valueObject(claim, "metadata")
			metadata["uid"], metadata["resourceVersion"] = "94ebec25-77de-4a46-8b10-a06a258ff6af", "121"
			claimID := benchmarkIdentity(claim)
			handle := "pvc-" + claimID.UID
			valueObject(claim, "spec")["volumeName"] = handle
			claim["status"] = object{"phase": "Bound"}
			pv := object{
				"apiVersion": "v1", "kind": "PersistentVolume",
				"metadata": object{"name": handle, "uid": "d65de365-918f-40c7-8cb6-660a260837a4", "resourceVersion": "122"},
				"spec": object{
					"persistentVolumeReclaimPolicy": "Retain", "storageClassName": "longhorn-v2",
					"volumeMode": "Filesystem", "accessModes": []any{"ReadWriteOnce"},
					"capacity": object{"storage": "20Gi"}, "csi": object{"driver": "driver.longhorn.io", "volumeHandle": handle},
					"claimRef": object{"name": claimID.Name, "namespace": fleetDMNamespace, "uid": claimID.UID},
				},
				"status": object{"phase": "Bound"},
			}
			backend := object{
				"apiVersion": "longhorn.io/v1beta2", "kind": "Volume",
				"metadata": object{"name": handle, "namespace": "longhorn-system", "uid": "e5012fb4-3648-4994-8463-1d35fd3919e2", "resourceVersion": "123"},
				"spec":     object{"dataEngine": "v2", "size": fleetDMStageBytes},
				"status":   object{"state": "detached"},
			}
			ticket := object{
				"apiVersion": "longhorn.io/v1beta2", "kind": "VolumeAttachment",
				"metadata": object{
					"name": handle, "namespace": "longhorn-system", "uid": "65962582-c36c-4957-b4b2-0a864cf9a0a9", "resourceVersion": "124",
					"ownerReferences": []any{object{
						"apiVersion": "longhorn.io/v1beta2", "kind": "Volume", "name": handle, "uid": benchmarkIdentity(backend).UID,
					}},
				},
				"spec": object{"volume": handle}, "status": object{},
			}
			attachments := []object{}
			switch failure {
			case "foreign claim namespace":
				valueObject(pv, "spec", "claimRef")["namespace"] = corootKeeperNamespace
			case "reclaim changed":
				valueObject(pv, "spec")["persistentVolumeReclaimPolicy"] = "Delete"
			case "PV not bound":
				valueObject(pv, "status")["phase"] = "Released"
			case "native ticket remains":
				valueObject(ticket, "spec")["attachmentTickets"] = object{"probe": object{}}
			case "CSI attachment remains":
				attachments = []object{{"spec": object{"source": object{"persistentVolumeName": handle}}}}
			}
			r := fleetDMStageRecord{Run: run, Source: source, Claim: claimID,
				PV: benchmarkIdentity(pv), Volume: benchmarkIdentity(backend),
				Probe: benchmarkResource{Name: fleetDMStageProbeStem + run, Namespace: fleetDMNamespace}}
			var reads int
			readback := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if data != nil || program != "kubectl" || len(args) < 5 || args[2] != "get" {
					t.Fatalf("unexpected stage readback command: %s %v", program, args)
				}
				reads++
				switch args[3] {
				case "pod":
					return nil, nil
				case "pods":
					return []byte(`{"items":[]}`), nil
				case "persistentvolumeclaim":
					return json.Marshal(claim)
				case "persistentvolume":
					return json.Marshal(pv)
				case "volumes.longhorn.io":
					return json.Marshal(backend)
				case "volumeattachments.longhorn.io":
					return json.Marshal(ticket)
				case "volumeattachments.storage.k8s.io":
					return json.Marshal(object{"items": attachments})
				default:
					return nil, errors.New("unexpected fixture request")
				}
			}}
			err := readback.verifyFleetDMStageDetached(t.Context(), r)
			if (err == nil) != (failure == "") || failure == "" && reads != 7 {
				t.Fatalf("unexpected detached readback after %d requests: %v", reads, err)
			}
		})
	}
}
