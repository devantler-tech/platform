package main

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestReplacementArchiveRequiresCompletedSnapshotOnCurrentBinding(t *testing.T) {
	const namespace = "openbao"
	const archive = "vault-snapshots-recovery-v2"
	for _, scenario := range []string{"current", "no job", "retired CronJob", "unrelated claim", "no snapshot mount",
		"read-only snapshot mount", "failed job", "no completion", "prior claim", "prior PV", "prior volume"} {
		t.Run(scenario, func(t *testing.T) {
			now := time.Now().UTC()
			stamp := func(minutesAgo int) string {
				return now.Add(-time.Duration(minutesAgo) * time.Minute).Format(time.RFC3339)
			}
			resource := func(api, kind, ns, name, uid string) object {
				return object{"apiVersion": api, "kind": kind, "metadata": object{"name": name, "namespace": ns,
					"uid": uid, "resourceVersion": "31", "creationTimestamp": stamp(120)}}
			}
			pod := func(name string, writable, mounted bool) object {
				container := object{"name": "snapshot"}
				if mounted {
					container["volumeMounts"] = []any{object{"name": "snapshots", "mountPath": "/snapshots", "readOnly": !writable}}
				}
				return object{"spec": object{"volumes": []any{object{"name": "snapshots", "persistentVolumeClaim": object{"claimName": name}}},
					"initContainers": []any{container}}}
			}
			cron := resource("batch/v1", "CronJob", namespace, "vault-snapshot", "f086c8ce-a1c3-4f66-8878-68efeb1ace54")
			cron["spec"] = object{"jobTemplate": object{"spec": object{"template": pod(archive, true, true)}}}
			cron["status"] = object{"lastSuccessfulTime": stamp(30)}
			claim := resource("v1", "PersistentVolumeClaim", namespace, archive, "83dca422-e3ff-489a-bc74-ad6d6814a528")
			claim["spec"] = object{"storageClassName": "longhorn-v2", "volumeName": "replacement"}
			claim["status"] = object{"phase": "Bound"}
			pv := resource("v1", "PersistentVolume", "", "replacement", "8446f1c8-01b1-4f22-b7e8-053ed6b08551")
			pv["spec"] = object{"storageClassName": "longhorn-v2", "persistentVolumeReclaimPolicy": "Retain",
				"claimRef": object{"namespace": namespace, "name": archive, "uid": text(claim, "metadata", "uid")},
				"csi":      object{"driver": "driver.longhorn.io", "volumeHandle": "replacement"}}
			pv["status"] = object{"phase": "Bound"}
			volume := resource("longhorn.io/v1beta2", "Volume", "longhorn-system", "replacement", "5699f99a-8969-4aea-903d-ba1fe543b1e3")
			volume["spec"] = object{"dataEngine": "v2"}
			volume["status"] = object{"kubernetesStatus": object{"pvcName": archive, "pvName": "replacement", "namespace": namespace}}
			job := resource("batch/v1", "Job", namespace, "vault-snapshot-1", "eb38ac65-488a-453e-ace8-ae141027e218")
			owner := object{"apiVersion": "batch/v1", "kind": "CronJob", "name": "vault-snapshot", "uid": text(cron, "metadata", "uid"), "controller": true}
			valueObject(job, "metadata")["ownerReferences"] = []any{owner}
			valueObject(job, "metadata")["creationTimestamp"] = stamp(31)
			status := object{"completionTime": stamp(30), "succeeded": float64(1), "conditions": []any{object{"type": "Complete", "status": "True"}}}
			job["status"] = status
			job["spec"] = object{"template": pod(archive, true, true)}
			jobs := []object{job}
			switch scenario {
			case "no job":
				jobs = []object{}
			case "retired CronJob":
				owner["uid"] = "4ad82be7-a85e-462e-9efb-0e4977898188"
			case "unrelated claim":
				job["spec"] = object{"template": pod("previous-archive", true, true)}
			case "no snapshot mount":
				job["spec"] = object{"template": pod(archive, true, false)}
			case "read-only snapshot mount":
				job["spec"] = object{"template": pod(archive, false, true)}
			case "failed job":
				status["conditions"] = []any{object{"type": "Failed", "status": "True"}}
			case "no completion":
				delete(status, "completionTime")
			case "prior claim":
				valueObject(claim, "metadata")["creationTimestamp"] = stamp(20)
			case "prior PV":
				valueObject(pv, "metadata")["creationTimestamp"] = stamp(20)
			case "prior volume":
				valueObject(volume, "metadata")["creationTimestamp"] = stamp(20)
			}
			resources := map[string]object{"cronjob": cron, "persistentvolumeclaim": claim, "persistentvolume": pv,
				"volumes.longhorn.io": volume, "jobs": {"items": jobs}}
			c := client{context: "admin@prod", run: func(_ context.Context, payload []byte, program string, args ...string) ([]byte, error) {
				if payload != nil || program != "kubectl" || len(args) < 4 || args[2] != "get" || resources[args[3]] == nil {
					t.Fatal("unexpected operation in replacement archive observation")
				}
				return json.Marshal(resources[args[3]])
			}}
			if err := verifyReplacementSnapshotArchive(t.Context(), c); (err == nil) != (scenario == "current") {
				t.Fatalf("verification should require a Job against the current replacement: %v", err)
			}
		})
	}
}
