package main

import (
	"slices"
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
