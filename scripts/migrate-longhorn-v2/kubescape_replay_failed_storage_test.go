package main

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestKubescapeReplayFailureBindsTheScratchBeforeJournalingRetirement(t *testing.T) {
	for _, trial := range []struct {
		name                string
		bound, selectedNode bool
		pvPolicy            string
		engine              string
		phantomPV           bool
		verifierPhase       string
		want                bool
	}{
		{name: "unprovisioned claim and empty backend", want: true},
		{name: "unprovisioned claim with an active provisioner", selectedNode: true},
		{name: "pending claim with a PV", phantomPV: true},
		{name: "exact V2 Retain allocation", bound: true, pvPolicy: "Retain", engine: "v2", want: true},
		{name: "automatic reclaim before release", bound: true, pvPolicy: "Delete", engine: "v2"},
		{name: "unexpected storage engine", bound: true, pvPolicy: "Retain", engine: "v1"},
		{name: "completed transfer and failed verifier", bound: true, pvPolicy: "Retain", engine: "v2", verifierPhase: "Failed", want: true},
		{name: "completed transfer and successful verifier", bound: true, pvPolicy: "Retain", engine: "v2", verifierPhase: "Succeeded"},
	} {
		t.Run(trial.name, func(t *testing.T) {
			r := kubescapeReplayCompletedFixture(t)
			podID := r.Attachment.Pod
			r.Result, r.Attachment = nil, nil
			assets, err := r.replayAssets()
			if err != nil {
				t.Fatal(err)
			}
			restore := cloneKubescapeReplayFixture(assets.Restore.restore)
			restoreMeta := valueObject(restore, "metadata")
			restoreMeta["uid"], restoreMeta["resourceVersion"] = r.asset("restore").UID, "259"
			restore["status"] = object{"phase": "FailedValidation"}
			pods, transfers := []object{}, []object{}
			if trial.verifierPhase != "" {
				const finished = "2026-12-15T14:00:00Z"
				restore["status"] = object{"phase": "Completed", "completionTimestamp": finished}
				spec := valueObject(restore, "spec")
				spec["excludedResources"] = append(slices.Clone(spec["excludedResources"].([]any)), "nodes", "events", "events.events.k8s.io",
					"backups.velero.io", "restores.velero.io", "resticrepositories.velero.io", "csinodes.storage.k8s.io",
					"volumeattachments.storage.k8s.io", "backuprepositories.velero.io")
				restoreID, claimID := r.asset("restore"), r.asset("claim")
				pod := assets.verifierPod(podID.Name, restoreID)
				meta := valueObject(pod, "metadata")
				meta["uid"], meta["resourceVersion"] = podID.UID, "264"
				valueObject(pod, "spec")["serviceAccountName"] = "default"
				pod["status"] = object{"phase": trial.verifierPhase}
				pods = append(pods, pod)
				payload := kubescapeRestorePayload(r.Archive.Source, assets)
				child := rustFSObject("velero.io/v1", "PodVolumeRestore", "velero", "replay-done", 265,
					object{"pod": object{"kind": "Pod", "name": podID.Name, "namespace": podID.Namespace, "uid": podID.UID},
						"sourceNamespace": payload.Namespace, "volume": payload.Volume, "backupStorageLocation": payload.Location,
						"snapshotID": payload.Snapshot, "snapshotSize": float64(payload.Bytes), "uploaderType": "kopia"},
					object{"phase": "Completed", "completionTimestamp": finished,
						"progress": object{"bytesDone": float64(payload.Bytes), "totalBytes": float64(payload.Bytes)}})
				meta = valueObject(child, "metadata")
				meta["labels"] = object{"velero.io/restore-name": restoreID.Name, "velero.io/restore-uid": restoreID.UID,
					"velero.io/pod-uid": podID.UID, "velero.io/pvc-uid": claimID.UID}
				meta["ownerReferences"] = []any{
					object{"apiVersion": "velero.io/v1", "kind": "Restore", "name": restoreID.Name, "uid": restoreID.UID, "controller": true},
				}
				transfers = append(transfers, child)
			}
			claim := cloneKubescapeReplayFixture(assets.Restore.claim)
			claimID := r.asset("claim")
			claimMeta := valueObject(claim, "metadata")
			claimMeta["uid"], claimMeta["resourceVersion"] = claimID.UID, "260"
			claim["status"] = object{"phase": "Pending"}
			pvName := "pvc-" + claimID.UID
			size := text(claim, "spec", "resources", "requests", "storage")
			pv := rustFSObject("v1", "PersistentVolume", "", pvName, 261, object{
				"capacity": object{"storage": size}, "volumeMode": "Filesystem", "accessModes": []any{"ReadWriteOnce"},
				"persistentVolumeReclaimPolicy": trial.pvPolicy, "storageClassName": "longhorn-v2",
				"csi":      object{"driver": "driver.longhorn.io", "volumeHandle": pvName},
				"claimRef": object{"name": claimID.Name, "namespace": claimID.Namespace, "uid": claimID.UID},
			}, object{"phase": "Bound"})
			volume := rustFSObject("longhorn.io/v1beta2", "Volume", "longhorn-system", pvName, 262,
				object{"dataEngine": trial.engine, "size": strconv.FormatUint(providerVolumeBytes(size), 10)},
				object{"kubernetesStatus": object{"pvName": pvName, "pvcName": claimID.Name, "namespace": claimID.Namespace}})
			if trial.bound {
				valueObject(claim, "spec")["volumeName"] = pvName
				claim["status"] = object{"phase": "Bound", "capacity": object{"storage": size}}
			}
			if trial.selectedNode {
				claimMeta["annotations"] = object{"volume.kubernetes.io/selected-node": "worker-a"}
			}
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if len(data) != 0 || program != "kubectl" || len(args) < 4 || args[2] != "get" {
					t.Fatal("reading failed storage must make only native GETs")
				}
				switch args[3] {
				case "restores.velero.io":
					return json.Marshal(restore)
				case "pods":
					return json.Marshal(object{"items": pods})
				case "podvolumerestores.velero.io":
					return json.Marshal(object{"items": transfers})
				case "pod":
					return nil, nil
				case "persistentvolumeclaim":
					if strings.HasSuffix(args[4], "-cache") {
						return nil, nil
					}
					return json.Marshal(claim)
				case "persistentvolume":
					return json.Marshal(pv)
				case "volumes.longhorn.io":
					if args[4] == pvName {
						return json.Marshal(volume)
					}
				case "persistentvolumes":
					if trial.phantomPV {
						return json.Marshal(object{"items": []object{pv}})
					}
				}
				return []byte(`{"items":[]}`), nil
			}}
			j := kubescapeReplayJournal{Record: r}
			failure, err := j.readKubescapeReplayFailure(t.Context(), c, assets)
			if (err == nil) != trial.want {
				t.Fatalf("read failed scratch: %v, want accepted=%t", err, trial.want)
			}
			if !trial.want {
				return
			}
			if trial.bound && (failure.PV != benchmarkIdentity(pv) || failure.Volume != benchmarkIdentity(volume)) ||
				!trial.bound && (failure.PV != (benchmarkResource{}) || failure.Volume != (benchmarkResource{})) {
				t.Fatalf("wrong storage evidence %+v", failure)
			}
			r.Failure, r.Retirement = &failure, kubescapeRetireVerifier
			if _, err := r.manifest(); err != nil {
				t.Fatalf("could not journal qualified failed storage: %v", err)
			}
			r.Result = &benchmarkResource{Name: "other-transfer", Namespace: "velero", UID: rustFSFixtureUID(263)}
			if _, err := r.manifest(); err == nil {
				t.Fatal("failure cannot also be a verified result")
			}
		})
	}
}

func TestKubescapeFailedTransferExposureBlocksScratchRetirement(t *testing.T) {
	transfer := benchmarkResource{Name: "replay-transfer", Namespace: "velero", UID: rustFSFixtureUID(281)}
	for _, leftover := range []string{"", "pod", "persistentvolumeclaim", "persistentvolumes", "volumes.longhorn.io"} {
		t.Run("remaining-"+leftover, func(t *testing.T) {
			var reads []string
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if len(data) != 0 || program != "kubectl" || len(args) < 4 || args[2] != "get" {
					t.Fatal("exposure checks must be read only")
				}
				kind := args[3]
				reads = append(reads, kind)
				switch kind {
				case "pod", "persistentvolumeclaim":
					name := transfer.Name
					if kind == "persistentvolumeclaim" {
						name += "-cache"
					}
					if args[4] != name || !strings.Contains(strings.Join(args, " "), "--namespace=velero") {
						t.Fatalf("unexpected exposer resource %v", args)
					}
					if leftover == kind {
						return json.Marshal(rustFSObject("v1", "Pod", "velero", name, 282, nil, nil))
					}
					return nil, nil
				case "persistentvolumes":
					items := []object{}
					if leftover == kind {
						pv := rustFSObject("v1", "PersistentVolume", "", "remote-cache", 283,
							object{"claimRef": object{"namespace": "velero", "name": transfer.Name + "-cache"}}, nil)
						items = append(items, pv)
					}
					return json.Marshal(object{"items": items})
				case "volumes.longhorn.io":
					items := []object{}
					if leftover == kind {
						cache := object{"namespace": "velero", "pvcName": transfer.Name + "-cache"}
						items = append(items, rustFSObject("longhorn.io/v1beta2", "Volume", "longhorn-system", "cache-backend", 284,
							nil, object{"kubernetesStatus": cache}))
					}
					return json.Marshal(object{"items": items})
				default:
					t.Fatalf("unexpected exposer read %v", args)
					return nil, nil
				}
			}}
			err := verifyKubescapeTransferExposureAbsent(t.Context(), c, transfer)
			if (err == nil) != (leftover == "") || leftover == "" && len(reads) != 4 {
				t.Fatalf("exposure verification with %q returned %v after %v", leftover, err, reads)
			}
		})
	}
}
