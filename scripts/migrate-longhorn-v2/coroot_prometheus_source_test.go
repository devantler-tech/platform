package main

import "testing"

func TestCorootPrometheusBindsOneServingWriterAndRetainedProviderDisk(t *testing.T) {
	for _, drift := range []string{"", "foreign controller", "stale deployment", "foreign replica set", "foreign pod",
		"changed image", "another claim consumer", "wrong reclaim policy", "detached provider", "unqualified node"} {
		t.Run(drift, func(t *testing.T) {
			native := func(api, kind, name, namespace, uid string) object {
				return object{"apiVersion": api, "kind": kind, "metadata": object{
					"name": name, "namespace": namespace, "uid": uid, "resourceVersion": "23",
				}}
			}
			link := func(child, parent object) {
				valueObject(child, "metadata")["ownerReferences"] = []any{object{
					"apiVersion": parent["apiVersion"], "kind": parent["kind"], "name": text(parent, "metadata", "name"),
					"uid": text(parent, "metadata", "uid"), "controller": true,
				}}
			}
			owner := native("coroot.com/v1", "Coroot", "coroot", "observability", "10000000-0000-0000-0000-000000000001")
			deployment := native("apps/v1", "Deployment", "coroot-prometheus", "observability", "10000000-0000-0000-0000-000000000002")
			link(deployment, owner)
			valueObject(deployment, "metadata")["generation"] = float64(3)
			deployment["spec"] = object{"replicas": float64(1), "strategy": object{"type": "Recreate"}}
			deployment["status"] = object{"observedGeneration": float64(3), "replicas": float64(1), "updatedReplicas": float64(1),
				"readyReplicas": float64(1), "availableReplicas": float64(1)}
			replica := native("apps/v1", "ReplicaSet", "coroot-prometheus-a", "observability", "10000000-0000-0000-0000-000000000003")
			link(replica, deployment)
			pod := native("v1", "Pod", "coroot-prometheus-a-b", "observability", "10000000-0000-0000-0000-000000000004")
			link(pod, replica)
			pod["status"] = object{"phase": "Running", "conditions": readyConditions(), "containerStatuses": []any{object{
				"name": "prometheus", "imageID": corootPrometheusImage, "ready": true,
				"containerID": "containerd://29b14ab0e9236605dbe872bc0ba7d03ebdf65944f80106c94aeef352219b2991",
				"state":       object{"running": object{"startedAt": "2026-12-03T00:00:00Z"}},
			}}}
			pod["spec"] = object{"nodeName": "prod-worker-1", "volumes": []any{object{
				"name": "data", "persistentVolumeClaim": object{"claimName": "data-coroot-prometheus"},
			}}, "containers": []any{object{
				"name": "prometheus", "volumeMounts": []any{object{"name": "data", "mountPath": "/data"}},
			}}}
			claim := native("v1", "PersistentVolumeClaim", "data-coroot-prometheus", "observability", "10000000-0000-0000-0000-000000000005")
			claim["spec"] = object{"storageClassName": "hcloud", "volumeName": "pv-prometheus", "volumeMode": "Filesystem",
				"accessModes": []any{"ReadWriteOnce"}, "resources": object{"requests": object{"storage": "20Gi"}}}
			claim["status"] = object{"phase": "Bound", "capacity": object{"storage": "20Gi"}}
			pv := native("v1", "PersistentVolume", "pv-prometheus", "", "10000000-0000-0000-0000-000000000006")
			pv["spec"] = object{"storageClassName": "hcloud", "persistentVolumeReclaimPolicy": "Retain", "volumeMode": "Filesystem",
				"accessModes": []any{"ReadWriteOnce"}, "capacity": object{"storage": "20Gi"},
				"claimRef": object{"name": "data-coroot-prometheus", "namespace": "observability", "uid": text(claim, "metadata", "uid")},
				"csi":      object{"driver": hetznerCSIDriver, "volumeHandle": "112233"}}
			pv["status"] = object{"phase": "Bound"}
			attachment := native("storage.k8s.io/v1", "VolumeAttachment", "attachment-prometheus", "", "10000000-0000-0000-0000-000000000007")
			attachment["spec"] = object{"attacher": hetznerCSIDriver, "source": object{"persistentVolumeName": "pv-prometheus"}, "nodeName": "prod-worker-1"}
			attachment["status"] = object{"attached": true}
			graph := corootPrometheusStorageGraph{owner: owner, deployment: deployment, replica: replica, claim: claim, pv: pv,
				pods: []object{pod}, attachments: []object{attachment}}
			switch drift {
			case "foreign controller":
				link(deployment, pod)
			case "stale deployment":
				valueObject(deployment, "status")["observedGeneration"] = float64(2)
			case "foreign replica set":
				link(replica, owner)
			case "foreign pod":
				link(pod, owner)
			case "changed image":
				value(pod, "status", "containerStatuses").([]any)[0].(object)["imageID"] = "unreviewed"
			case "another claim consumer":
				graph.pods = append(graph.pods, pod)
			case "wrong reclaim policy":
				valueObject(pv, "spec")["persistentVolumeReclaimPolicy"] = "Delete"
			case "detached provider":
				valueObject(attachment, "status")["attached"] = false
			case "unqualified node":
				valueObject(pod, "spec")["nodeName"] = "other-node"
			}
			bound, err := bindCorootPrometheusSource(graph)
			if (err == nil) != (drift == "") {
				t.Fatalf("unexpected source result: %v", err)
			}
			if err == nil && (bound.Volume.Claim != "data-coroot-prometheus" || bound.Volume.RequestedBytes != 20*recoveryGiB ||
				bound.Pod != benchmarkIdentity(pod) || bound.Attachment != benchmarkIdentity(attachment)) {
				t.Fatal("the verified source changed its workload or volume identity")
			}
		})
	}
}
