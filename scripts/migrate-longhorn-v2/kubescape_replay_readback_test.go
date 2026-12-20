package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestKubescapeReplayReadbackBindsTheCompletedVerifierToTheExactTransfer(t *testing.T) {
	archived, backup, helper, verifier, samples := kubescapeReplayAssetsFixture()
	assets, err := makeKubescapeReplayAssets(kubescapeReplayTestRun, archived, backup, helper, verifier, kubescapeReplayTestExecutor, samples)
	if err != nil {
		t.Fatal(err)
	}
	scope := kubescapeReplayPrefix + kubescapeReplayTestRun
	const schedule = "velero-daily-full"
	valueObject(assets.Restore.restore, "metadata")["annotations"] = object{filesystemReplaySchedule: schedule}
	source := kubescapeReplaySource{Pod: archived, Backup: backup, BackupSchedule: schedule,
		Claim: benchmarkResource{Name: "kubescape-storage-v2", Namespace: kubescapeReplayNamespace, UID: rustFSFixtureUID(70)}}
	verifierImageID := kubescapeReplayImage + strings.Repeat("c", 64)
	const finished = "2026-12-15T14:00:00Z"
	const receipt = "KUBESCAPE_ARCHIVE=VERIFIED metadata=INTEGRAL manifests=1 writesToArchive=0\n"

	for _, test := range []struct {
		name      string
		mutate    func(restore, pod, witness, child object, ids *kubescapeReplayIdentity)
		log       string
		duplicate bool
		want      bool
	}{
		{name: "exact completed snapshot and verifier", log: receipt, want: true},
		{name: "the runtime reports the signed index", log: receipt, want: true, mutate: func(_, pod, _, _ object, _ *kubescapeReplayIdentity) {
			value(pod, "status", "containerStatuses").([]any)[0].(object)["imageID"] = verifier
		}},
		{name: "one manifest was not verified", log: strings.Replace(receipt, "manifests=1", "manifests=0", 1)},
		{name: "wrong Kopia snapshot", log: receipt, mutate: func(_, _, _, child object, _ *kubescapeReplayIdentity) {
			valueObject(child, "spec")["snapshotID"] = strings.Repeat("e", 32)
		}},
		{name: "contradictory transfer", log: receipt, duplicate: true},
		{name: "wrong scratch claim", log: receipt, mutate: func(_, _, _, child object, _ *kubescapeReplayIdentity) {
			valueObject(child, "metadata", "labels")["velero.io/pvc-uid"] = rustFSFixtureUID(91)
		}},
		{name: "reused source claim", log: receipt, mutate: func(_, _, _, child object, ids *kubescapeReplayIdentity) {
			ids.Claim.UID = source.Claim.UID
			valueObject(child, "metadata", "labels")["velero.io/pvc-uid"] = source.Claim.UID
		}},
		{name: "replaced witness identity", log: receipt, mutate: func(_, _, witness, _ object, _ *kubescapeReplayIdentity) {
			valueObject(witness, "metadata")["uid"] = rustFSFixtureUID(92)
		}},
		{name: "mutable witness", log: receipt, mutate: func(_, _, witness, _ object, _ *kubescapeReplayIdentity) {
			witness["immutable"] = false
		}},
		{name: "different verifier executable", log: receipt, mutate: func(_, pod, _, _ object, _ *kubescapeReplayIdentity) {
			value(pod, "status", "containerStatuses").([]any)[0].(object)["imageID"] = kubescapeReplayImage + strings.Repeat("d", 64)
		}},
		{name: "restore changed scope", log: receipt, mutate: func(restore, _, _, _ object, _ *kubescapeReplayIdentity) {
			valueObject(restore, "spec")["restorePVs"] = true
		}},
		{name: "controller used the wrong schedule", log: receipt, mutate: func(restore, _, _, _ object, _ *kubescapeReplayIdentity) {
			valueObject(restore, "spec")["scheduleName"] = "unrelated-schedule"
		}},
		{name: "completed restore is missing the schedule", log: receipt, mutate: func(restore, _, _, _ object, _ *kubescapeReplayIdentity) {
			delete(valueObject(restore, "spec"), "scheduleName")
		}},
		{name: "restore changed the exact backup within the same schedule", log: receipt, mutate: func(restore, _, _, _ object, _ *kubescapeReplayIdentity) {
			valueObject(restore, "spec")["backupName"] = "a-later-backup"
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			restore := rustFSObject("velero.io/v1", "Restore", "velero", scope, 71, cloneKubescapeReplayFixture(valueObject(assets.Restore.restore, "spec")),
				object{"phase": "Completed", "completionTimestamp": finished})
			valueObject(restore, "metadata")["labels"] = value(assets.Restore.restore, "metadata", "labels")
			valueObject(restore, "metadata")["annotations"] = object{filesystemReplaySchedule: schedule}
			spec := valueObject(restore, "spec")
			spec["scheduleName"] = schedule
			spec["excludedResources"] = append(slices.Clone(spec["excludedResources"].([]any)), "nodes", "events", "events.events.k8s.io",
				"backups.velero.io", "restores.velero.io", "resticrepositories.velero.io", "csinodes.storage.k8s.io",
				"volumeattachments.storage.k8s.io", "backuprepositories.velero.io")
			witness := cloneKubescapeReplayFixture(assets.Witness)
			valueObject(witness, "metadata")["uid"] = rustFSFixtureUID(72)
			valueObject(witness, "metadata")["resourceVersion"] = "33"

			process := func(name, image string) object {
				return object{"name": name, "imageID": image, "restartCount": float64(0),
					"state": object{"terminated": object{"exitCode": float64(0), "reason": "Completed", "finishedAt": finished}}}
			}
			podSpec := kubescapeReplayPodSpec(helper, verifier, text(witness, "metadata", "name"))
			podSpec["serviceAccountName"], podSpec["nodeName"] = "default", "worker-a"
			value(podSpec, "initContainers").([]any)[0].(object)["args"] = []any{text(restore, "metadata", "uid")}
			pod := rustFSObject("v1", "Pod", scope, archived.Name, 73, podSpec,
				object{"phase": "Succeeded", "initContainerStatuses": []any{process("restore-wait", helper)},
					"containerStatuses": []any{process("verify", verifierImageID)}})
			valueObject(pod, "metadata")["labels"] = object{kubescapeReplayOwner: kubescapeReplayTestRun,
				"velero.io/backup-name": backup.Parent.Name, "velero.io/restore-name": scope, "velero.io/exclude-from-backup": "true"}
			node := rustFSObject("v1", "Node", "", "worker-a", 74, nil,
				object{"nodeInfo": object{"architecture": "amd64", "operatingSystem": "linux"}})
			valueObject(node, "metadata")["labels"] = object{"kubernetes.io/hostname": "worker-a"}

			ids := kubescapeReplayIdentity{Restore: benchmarkIdentity(restore), Pod: benchmarkIdentity(pod), Witness: benchmarkIdentity(witness),
				Claim: benchmarkResource{Name: kubescapeReplayClaim, Namespace: scope, UID: rustFSFixtureUID(75)}}
			child := rustFSObject("velero.io/v1", "PodVolumeRestore", "velero", scope+"-payload", 76,
				object{"pod": object{"name": ids.Pod.Name, "namespace": scope, "uid": ids.Pod.UID, "kind": "Pod"},
					"volume": "data", "backupStorageLocation": "default", "uploaderType": "kopia",
					"sourceNamespace": kubescapeReplayNamespace, "snapshotID": backup.Snapshot, "snapshotSize": float64(backup.Bytes)},
				object{"phase": "Completed", "completionTimestamp": finished,
					"progress": object{"bytesDone": float64(backup.Bytes), "totalBytes": float64(backup.Bytes)}})
			meta := valueObject(child, "metadata")
			meta["labels"] = object{"velero.io/restore-name": scope, "velero.io/restore-uid": ids.Restore.UID,
				"velero.io/pod-uid": ids.Pod.UID, "velero.io/pvc-uid": ids.Claim.UID}
			meta["ownerReferences"] = []any{object{"apiVersion": "velero.io/v1", "kind": "Restore", "name": scope, "uid": ids.Restore.UID, "controller": true}}

			if test.mutate != nil {
				test.mutate(restore, pod, witness, child, &ids)
			}
			transfers := []object{child}
			if test.duplicate {
				other := cloneKubescapeReplayFixture(child)
				valueObject(other, "metadata")["name"] = scope + "-other"
				valueObject(other, "metadata")["uid"] = rustFSFixtureUID(80)
				transfers = append(transfers, other)
			}
			result, err := qualifyKubescapeReplayReadback(kubescapeReplayTestRun, source, ids, assets,
				verifierImageID, restore, pod, node, witness, transfers, []byte(test.log))
			if test.want && (err != nil || result != benchmarkIdentity(child)) {
				t.Fatalf("the exact recovery graph was refused: %v", err)
			}
			if !test.want && err == nil {
				t.Fatal("an altered or incomplete recovery graph was admitted")
			}
			if test.name == "exact completed snapshot and verifier" {
				t.Run("completed scratch detached before observation", func(t *testing.T) {
					checkKubescapeDetachedReadback(t, source, ids, assets, restore, pod, node, witness, child, receipt)
				})
			}
		})
	}
}

func checkKubescapeDetachedReadback(t *testing.T, source kubescapeReplaySource, ids kubescapeReplayIdentity,
	assets kubescapeReplayAssets, restore, pod, node, witness, child object, receipt string,
) {
	t.Helper()
	r, _ := kubescapeReplayJournalFixture(t)
	r.Archive.Source = source
	r.Assets = make([]benchmarkResource, len(kubescapeReplayRoles))
	for i, role := range kubescapeReplayRoles {
		switch role {
		case "restore":
			r.Assets[i] = ids.Restore
		case "claim":
			r.Assets[i] = ids.Claim
		case "witness":
			r.Assets[i] = ids.Witness
		}
	}
	name := "pvc-" + ids.Claim.UID
	claim := cloneKubescapeReplayFixture(assets.Restore.claim)
	valueObject(claim, "metadata")["uid"], valueObject(claim, "metadata")["resourceVersion"] = ids.Claim.UID, "37"
	valueObject(claim, "spec")["volumeName"] = name
	size := text(claim, "spec", "resources", "requests", "storage")
	bytes := strconv.FormatUint(providerVolumeBytes(size), 10)
	claim["status"] = object{"phase": "Bound", "capacity": object{"storage": size}}
	pv := rustFSObject("v1", "PersistentVolume", "", name, 181, object{
		"capacity": object{"storage": size}, "volumeMode": "Filesystem", "accessModes": []any{"ReadWriteOnce"},
		"persistentVolumeReclaimPolicy": "Retain", "storageClassName": "longhorn-v2",
		"csi":      object{"driver": "driver.longhorn.io", "volumeHandle": name},
		"claimRef": object{"name": ids.Claim.Name, "namespace": ids.Claim.Namespace, "uid": ids.Claim.UID},
	}, object{"phase": "Bound"})
	const namespace = "longhorn-system"
	const api = "longhorn.io/v1beta2"
	volume := rustFSObject(api, "Volume", namespace, name, 182, object{"dataEngine": "v2", "size": bytes},
		object{"state": "detached", "kubernetesStatus": object{"pvName": name, "pvcName": ids.Claim.Name, "namespace": ids.Claim.Namespace}})
	owner := []any{object{"apiVersion": api, "kind": "Volume", "name": name, "uid": benchmarkIdentity(volume).UID}}
	var replicas []object
	for i := range r.Storage.Disks {
		disk := cnpgRecoveryDiskBinding{Node: fmt.Sprintf("worker-%d", i), DiskUUID: rustFSFixtureUID(201 + i)}
		r.Storage.Disks[i] = disk
		replica := rustFSObject(api, "Replica", namespace, fmt.Sprintf("copy-%d", i), 211+i,
			object{"volumeName": name, "volumeSize": bytes, "dataEngine": "v2", "nodeID": disk.Node,
				"diskID": disk.DiskUUID, "active": true, "healthyAt": "2026-12-15T13:00:00Z"},
			object{"currentState": "stopped"})
		valueObject(replica, "metadata")["ownerReferences"] = owner
		replicas = append(replicas, replica)
	}
	for _, trial := range []struct {
		name        string
		receipt     string
		pending     bool
		missingCopy bool
		want        bool
	}{
		{name: "exact completed verifier and owned detached scratch", receipt: receipt, want: true},
		{name: "unverified verifier output", receipt: "unexpected result"},
		{name: "pending native attachment", receipt: receipt, pending: true},
		{name: "missing stopped replica", receipt: receipt, missingCopy: true},
	} {
		t.Run(trial.name, func(t *testing.T) {
			attachment := rustFSObject(api, "VolumeAttachment", namespace, name, 183, object{"volume": name}, nil)
			valueObject(attachment, "metadata")["ownerReferences"] = owner
			if trial.pending {
				valueObject(attachment, "spec")["attachmentTickets"] = object{"pending": object{}}
			}
			observedReplicas := replicas
			if trial.missingCopy {
				observedReplicas = replicas[:2]
			}
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if len(data) != 0 || program != "kubectl" || len(args) < 4 {
					t.Fatal("detached completion proof must be read-only")
				}
				if args[2] == "logs" {
					return []byte(trial.receipt), nil
				}
				if args[2] != "get" {
					t.Fatal("unexpected Kubernetes operation")
				}
				switch args[3] {
				case "persistentvolume":
					return json.Marshal(pv)
				case "volumes.longhorn.io":
					return json.Marshal(volume)
				case "replicas.longhorn.io":
					return json.Marshal(object{"items": observedReplicas})
				case "engines.longhorn.io":
					return json.Marshal(object{"items": []object{}})
				case "configmap":
					return json.Marshal(witness)
				case "podvolumerestores.velero.io":
					return json.Marshal(object{"items": []object{child}})
				case "pod":
					return json.Marshal(pod)
				case "volumeattachments.longhorn.io":
					return json.Marshal(attachment)
				case "volumeattachments.storage.k8s.io":
					return json.Marshal(object{"items": []object{}})
				default:
					t.Fatalf("unexpected native resource: %s", args[3])
					return nil, nil
				}
			}}
			gotPV, gotVolume, err := readKubescapeProofAttachment(t.Context(), c, r, assets, restore, pod, node, claim)
			if trial.want && (err != nil || gotPV != benchmarkIdentity(pv) || gotVolume != benchmarkIdentity(volume)) {
				t.Fatalf("the detached result did not bind the exact scratch PV and backend: %v", err)
			}
			if !trial.want && err == nil {
				t.Fatal("an incomplete or unsafe detached scratch was accepted")
			}
		})
	}
}

func cloneKubescapeReplayFixture(o object) object {
	cloned := make(object, len(o))
	for key, v := range o {
		if child, ok := v.(object); ok {
			cloned[key] = cloneKubescapeReplayFixture(child)
		} else {
			cloned[key] = v
		}
	}
	return cloned
}
