package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestRustFSStageReplacementResumesOnlyAfterPreservingTheVerifiedCopy(t *testing.T) {
	_, prior := rustFSActivationFixture(t)
	prior.Restore = rustFSOriginalRestore{
		Requested:   true,
		ReplicaSet:  benchmarkResource{Name: "rustfs-original", Namespace: rustFSNamespace, UID: rustFSFixtureUID(36)},
		VerifiedPod: benchmarkResource{Name: "rustfs-original-1", Namespace: rustFSNamespace, UID: rustFSFixtureUID(37)},
		Pod:         benchmarkResource{Name: "rustfs-original-1", Namespace: rustFSNamespace, UID: rustFSFixtureUID(37)},
		Fence:       benchmarkFenceReceipt{PolicyUID: rustFSFixtureUID(38), BindingUID: rustFSFixtureUID(39)},
	}
	if !prior.valid() || !rustFSRollbackRecorded(prior) {
		t.Fatal("invalid rollback fixture")
	}
	raw, err := json.Marshal(prior)
	if err != nil {
		t.Fatal(err)
	}
	copyCM := rustFSObject("v1", "ConfigMap", "longhorn-system", rustFSCopyJournalName, 40, nil, nil)
	valueObject(copyCM, "metadata")["annotations"] = object{rustFSCopyOwner: prior.Run + ":" + prior.Source}
	copyCM["data"] = object{"record": string(raw)}
	tests := []struct {
		name             string
		noArchive        bool
		mutable          bool
		reclaim          string
		attachment       bool
		ambiguousAttempt bool
		want             bool
	}{
		{name: "exact released copy and immutable receipt", reclaim: "Retain", want: true},
		{name: "missing receipt", noArchive: true, reclaim: "Retain"},
		{name: "rollback has no usable terminal workflow result", reclaim: "Retain", ambiguousAttempt: true},
		{name: "mutable receipt", mutable: true, reclaim: "Retain"},
		{name: "backend could be deleted by CSI", reclaim: "Delete"},
		{name: "remaining CSI attachment", reclaim: "Retain", attachment: true},
	}
	stage := prior.Stage
	for _, trial := range tests {
		t.Run(trial.name, func(t *testing.T) {
			archive := rustFSObject("v1", "ConfigMap", "longhorn-system", rustFSArchiveName(prior), 41, nil, nil)
			meta := valueObject(archive, "metadata")
			meta["annotations"] = valueObject(copyCM, "metadata", "annotations")
			meta["labels"] = object{rustFSArchiveStage: prior.StageID.UID}
			archive["immutable"], archive["data"] = !trial.mutable, object{"record": string(raw)}
			pv := rustFSObject("v1", "PersistentVolume", "", stage.PV.Name, 13,
				object{"persistentVolumeReclaimPolicy": trial.reclaim, "storageClassName": "longhorn-v2",
					"accessModes": []any{"ReadWriteOnce"}, "volumeMode": "Filesystem",
					"capacity": object{"storage": rustFSSize},
					"csi":      object{"driver": "driver.longhorn.io", "volumeHandle": stage.Volume.Name},
					"claimRef": object{"name": stage.Claim.Name, "namespace": stage.Claim.Namespace, "uid": stage.Claim.UID}},
				object{"phase": "Released"})
			backend := rustFSObject("longhorn.io/v1beta2", "Volume", "longhorn-system", stage.Volume.Name, 14,
				object{"dataEngine": "v2", "size": rustFSBytes}, object{"state": "detached"})
			native := rustFSObject("longhorn.io/v1beta2", "VolumeAttachment", "longhorn-system", stage.Volume.Name, 42,
				object{"volume": stage.Volume.Name, "attachmentTickets": object{}}, object{})
			valueObject(native, "metadata")["ownerReferences"] = []any{object{
				"apiVersion": "longhorn.io/v1beta2", "kind": "Volume", "name": stage.Volume.Name, "uid": stage.Volume.UID,
			}}
			var attachments []object
			if trial.attachment {
				attachments = append(attachments, object{"spec": object{"source": object{"persistentVolumeName": stage.PV.Name}}})
			}
			var stageCM object
			var sawAttempt bool
			if trial.ambiguousAttempt {
				stageCM, err = stage.object()
				if err != nil {
					t.Fatal(err)
				}
				meta := valueObject(stageCM, "metadata")
				meta["uid"], meta["resourceVersion"] = prior.StageID.UID, "23"
			}
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if trial.ambiguousAttempt && data == nil && program == "gh" && len(args) == 2 &&
					args[0] == "api" && args[1] == "repos/devantler-tech/platform/actions/runs/"+prior.AttemptRun {
					sawAttempt = true
					return json.Marshal(object{
						"id": 12345678907, "status": "completed", "conclusion": "neutral", "head_sha": prior.AttemptSource,
						"head_branch": "main", "event": "workflow_dispatch", "run_attempt": 1,
						"path": ".github/workflows/prepare-longhorn-v2-node.yaml",
					})
				}
				if data != nil || program != "kubectl" || len(args) < 3 || args[2] != "get" {
					t.Fatalf("the replacement resume attempted a write: %s %v", program, args)
				}
				switch strings.Join(args[3:], " ") {
				case "configmap " + rustFSCopyJournalName + " --output=json --namespace=longhorn-system --ignore-not-found":
					return json.Marshal(copyCM)
				case "configmap " + rustFSArchiveName(prior) + " --output=json --namespace=longhorn-system --ignore-not-found":
					if trial.noArchive {
						return nil, nil
					}
					return json.Marshal(archive)
				case "persistentvolume " + stage.PV.Name + " --output=json":
					return json.Marshal(pv)
				case "volumes.longhorn.io " + stage.Volume.Name + " --output=json --namespace=longhorn-system":
					return json.Marshal(backend)
				case "volumeattachments.longhorn.io " + stage.Volume.Name + " --output=json --namespace=longhorn-system":
					return json.Marshal(native)
				case "volumeattachments.storage.k8s.io --output=json":
					items := append([]object{}, attachments...)
					return json.Marshal(object{"kind": "List", "items": items})
				}
				t.Fatalf("unexpected replacement request: %s %v", program, args)
				return nil, nil
			}}
			initial := prior.Stage
			initial.Run, initial.AttemptRun = "12345678909", "12345678909"
			replaced, err := c.prepareRustFSStageReplacement(t.Context(), stageCM, initial)
			if trial.ambiguousAttempt && !sawAttempt {
				t.Fatal("replacement never validated the prior workflow")
			}
			if replaced || (err == nil) != trial.want {
				t.Fatalf("resume after releasing the binding changed replacement identity or result: %v, %v", replaced, err)
			}
		})
	}
}
