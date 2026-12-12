package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestRustFSObservationUsesOnlyExactReads(t *testing.T) {
	const source = "0123456789abcdef0123456789abcdef01234567"
	o := rustFSServingFixture()
	pv := text(o.pv, "metadata", "name")
	replicaSet := text(o.replicaSet, "metadata", "name")
	requests := map[string]any{
		"helmrelease substrate --output=json --namespace=ate-system":               o.release,
		"deployment rustfs --output=json --namespace=ate-system":                   o.deployment,
		"persistentvolumeclaim rustfs-data --output=json --namespace=ate-system":   o.claim,
		"persistentvolume " + pv + " --output=json":                                o.pv,
		"volumes.longhorn.io " + pv + " --output=json --namespace=longhorn-system": o.volume,
		"pods --output=json --namespace=ate-system":                                object{"kind": "List", "items": o.pods},
		"replicaset " + replicaSet + " --output=json --namespace=ate-system":       o.replicaSet,
		"volumeattachments.storage.k8s.io --output=json":                           object{"kind": "List", "items": o.attachments},
		"endpointslices.discovery.k8s.io --output=json --namespace=ate-system":     object{"kind": "List", "items": o.endpointSlices},
	}
	seen := map[string]int{}
	c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
		request := strings.Join(args, " ")
		if program == "git" && data == nil &&
			request == "ls-remote --exit-code https://github.com/devantler-tech/platform.git refs/heads/main" {
			seen[request]++
			return []byte(source + "\trefs/heads/main\n"), nil
		}
		if program != "kubectl" || data != nil || len(args) < 4 ||
			args[0] != "--context=admin@prod" || args[1] != "--request-timeout=20s" || args[2] != "get" {
			t.Fatalf("unexpected command or write: %s %s", program, request)
		}
		key := strings.Join(args[3:], " ")
		result, ok := requests[key]
		if !ok {
			t.Fatalf("unexpected request: %s", key)
		}
		seen[key]++
		return json.Marshal(result)
	}}
	_, confirmation, err := observeRustFS(t.Context(), c, source)
	if err != nil || !retentionDigest.MatchString(confirmation) {
		t.Fatalf("source observation failed: %v", err)
	}
	if len(seen) != len(requests)+1 {
		t.Fatalf("the source read did not reach every required object: %v", seen)
	}
	for request, count := range seen {
		if count != 2 {
			t.Errorf("%s read %d times, want 2", request, count)
		}
	}
}

func TestRustFSSourceObservation(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*rustFSObjects)
	}{
		{name: "serving retained source"},
		{name: "missing Helm retention", mutate: func(o *rustFSObjects) {
			delete(valueObject(o.claim, "metadata", "annotations"), "helm.sh/resource-policy")
		}},
		{name: "wrong serving pod owner", mutate: func(o *rustFSObjects) {
			valueObject(o.replicaSet, "metadata")["uid"] = rustFSFixtureUID(9)
		}},
		{name: "additional original consumer", mutate: func(o *rustFSObjects) {
			o.pods = append(o.pods, o.pods[0])
		}},
		{name: "endpoint still points at prior process", mutate: func(o *rustFSObjects) {
			valueObject(o.endpointSlices[0]["endpoints"].([]any)[0].(object), "targetRef")["uid"] = rustFSFixtureUID(9)
		}},
		{name: "endpoint address belongs to another Pod", mutate: func(o *rustFSObjects) {
			o.endpointSlices[0]["endpoints"].([]any)[0].(object)["addresses"] = []any{"10.42.0.13"}
		}},
		{name: "PV points at another claim UID", mutate: func(o *rustFSObjects) {
			valueObject(o.pv, "spec", "claimRef")["uid"] = rustFSFixtureUID(9)
		}},
		{name: "foreign attachment on another node", mutate: func(o *rustFSObjects) {
			o.attachments = append(o.attachments, rustFSObject("storage.k8s.io/v1", "VolumeAttachment", "", "another-attach", 10,
				object{"source": object{"persistentVolumeName": text(o.pv, "metadata", "name")}, "nodeName": "prod-worker-2", "attacher": "driver.longhorn.io"},
				object{"attached": true}))
		}},
		{name: "Longhorn no longer conclusively attached", mutate: func(o *rustFSObjects) {
			valueObject(o.volume, "status")["robustness"] = "degraded"
		}},
		{name: "running UID does not match the copy user", mutate: func(o *rustFSObjects) {
			valueObject(o.pods[0], "spec", "securityContext")["runAsUser"] = float64(0)
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			objects := rustFSServingFixture()
			if test.mutate != nil {
				test.mutate(&objects)
			}
			receipt, err := rustFSSourceIdentity(objects)
			if test.mutate != nil {
				if err == nil {
					t.Fatal("an unsafe source passed")
				}
				return
			}
			if err != nil || receipt.Claim.UID != rustFSFixtureUID(4) ||
				receipt.Pod.UID != rustFSFixtureUID(3) || receipt.Node != "prod-worker-1" {
				t.Fatalf("the serving source was not identified: %+v, %v", receipt, err)
			}
		})
	}
}

func TestRustFSProcessBindsThePinnedImage(t *testing.T) {
	tests := []struct {
		name    string
		imageID string
		want    bool
	}{
		{"digest reference", rustFSImageID, true},
		{"tag and digest reference", "docker.io/" + rustFSImage, true},
		{"wrong tag", "docker.io/" + rustFSImageRepository + ":other@" + rustFSImageDigest, false},
		{"wrong digest", "docker.io/" + rustFSImageRepository + "@sha256:" + strings.Repeat("a", 64), false},
		{"wrong repository", "docker.io/other/rustfs@" + rustFSImageDigest, false},
	}
	for _, trial := range tests {
		t.Run(trial.name, func(t *testing.T) {
			objects := rustFSServingFixture()
			original, err := rustFSSourceIdentity(objects)
			if err != nil {
				t.Fatal(err)
			}
			pod := objects.pods[0]
			value(pod, "status", "containerStatuses").([]any)[0].(object)["imageID"] = trial.imageID
			_, err = rustFSSourceIdentity(objects)
			if (err == nil) != trial.want || (rustFSOriginalContainer(pod, original) != nil) != trial.want {
				t.Fatalf("unexpected result for image ID %q: %v", trial.imageID, err)
			}
		})
	}
}

func rustFSFixtureUID(n int) string {
	return fmt.Sprintf("d253ec5f-d91a-4bb5-b196-%012d", n)
}

func rustFSObject(api, kind, namespace, name string, ordinal int, spec, status object) object {
	return object{
		"apiVersion": api, "kind": kind,
		"metadata": object{"namespace": namespace, "name": name, "uid": rustFSFixtureUID(ordinal),
			"resourceVersion": "23", "generation": float64(1)},
		"spec": spec, "status": status,
	}
}

func rustFSFixtureOwner(kind string, parent object) []any {
	return []any{object{
		"apiVersion": "apps/v1", "kind": kind, "name": text(parent, "metadata", "name"),
		"uid": text(parent, "metadata", "uid"), "controller": true,
	}}
}

func rustFSServingFixture() rustFSObjects {
	const (
		namespace = "ate-system"
		node      = "prod-worker-1"
	)
	pvName := "pvc-" + rustFSFixtureUID(4)
	ready := []any{object{"type": "Ready", "status": "True"}}
	podSpec := func() object {
		return object{
			"securityContext": object{"runAsUser": float64(10001), "runAsGroup": float64(10001), "fsGroup": float64(10001)},
			"volumes":         []any{object{"name": "data", "persistentVolumeClaim": object{"claimName": "rustfs-data"}}},
			"containers": []any{object{"name": "rustfs", "image": "rustfs/rustfs:1.0.3@sha256:9ca9559533b537d10482fe923288b676ad08f92a7069d9a17327fbae3cab688b",
				"volumeMounts": []any{object{"name": "data", "mountPath": "/data"}}}},
		}
	}
	oneReadyReplica := func() object {
		return object{"observedGeneration": float64(1), "replicas": float64(1),
			"readyReplicas": float64(1), "availableReplicas": float64(1), "updatedReplicas": float64(1)}
	}
	release := rustFSObject("helm.toolkit.fluxcd.io/v2", "HelmRelease", namespace, "substrate", 1,
		object{"chartRef": object{"kind": "OCIRepository", "name": "substrate"}},
		object{"observedGeneration": float64(1), "conditions": ready})
	deployment := rustFSObject("apps/v1", "Deployment", namespace, "rustfs", 2,
		object{"replicas": float64(1), "template": object{"spec": podSpec()}}, oneReadyReplica())
	valueObject(deployment, "metadata")["annotations"] = object{
		"meta.helm.sh/release-name": "substrate", "meta.helm.sh/release-namespace": namespace,
	}
	replicaSet := rustFSObject("apps/v1", "ReplicaSet", namespace, "rustfs-6d98", 8,
		object{"replicas": float64(1), "template": object{"spec": podSpec()}}, oneReadyReplica())
	valueObject(replicaSet, "metadata")["ownerReferences"] = rustFSFixtureOwner("Deployment", deployment)
	pod := rustFSObject("v1", "Pod", namespace, "rustfs-6d98-abc1", 3, podSpec(),
		object{"phase": "Running", "podIP": "10.42.0.12", "conditions": ready, "containerStatuses": []any{
			object{"name": "rustfs", "ready": true, "containerID": "containerd://" + strings.Repeat("c", 64),
				"imageID": rustFSImageID, "restartCount": float64(0),
				"state": object{"running": object{"startedAt": "2026-12-04T20:00:00Z"}}},
		}})
	valueObject(pod, "metadata")["ownerReferences"] = rustFSFixtureOwner("ReplicaSet", replicaSet)
	valueObject(pod, "spec")["nodeName"] = node
	claim := rustFSObject("v1", "PersistentVolumeClaim", namespace, "rustfs-data", 4,
		object{"volumeMode": "Filesystem", "accessModes": []any{"ReadWriteOnce"}, "volumeName": pvName,
			"storageClassName": "longhorn-wffc", "resources": object{"requests": object{"storage": "10Gi"}}},
		object{"phase": "Bound", "capacity": object{"storage": "10Gi"}})
	valueObject(claim, "metadata")["annotations"] = object{"helm.sh/resource-policy": "keep"}
	pv := rustFSObject("v1", "PersistentVolume", "", pvName, 5,
		object{"volumeMode": "Filesystem", "accessModes": []any{"ReadWriteOnce"}, "storageClassName": "longhorn-wffc",
			"persistentVolumeReclaimPolicy": "Retain", "capacity": object{"storage": "10Gi"},
			"claimRef": object{"namespace": namespace, "name": "rustfs-data", "uid": rustFSFixtureUID(4)},
			"csi":      object{"driver": "driver.longhorn.io", "volumeHandle": pvName}}, object{"phase": "Bound"})
	volume := rustFSObject("longhorn.io/v1beta2", "Volume", "longhorn-system", pvName, 6,
		object{"size": "10737418240", "dataEngine": "v1", "frontend": "blockdev", "encrypted": false, "numberOfReplicas": float64(3)},
		object{"state": "attached", "robustness": "healthy", "currentNodeID": node})
	attachment := rustFSObject("storage.k8s.io/v1", "VolumeAttachment", "", "csi-rustfs", 7,
		object{"source": object{"persistentVolumeName": pvName}, "nodeName": node, "attacher": "driver.longhorn.io"},
		object{"attached": true})
	endpointSlice := rustFSObject("discovery.k8s.io/v1", "EndpointSlice", namespace, "rustfs-ef37", 9, nil, nil)
	endpointSlice["addressType"] = "IPv4"
	valueObject(endpointSlice, "metadata")["labels"] = object{"kubernetes.io/service-name": "rustfs"}
	endpointSlice["ports"] = []any{object{"name": "api", "port": float64(9000), "protocol": "TCP"}}
	endpointSlice["endpoints"] = []any{object{"addresses": []any{"10.42.0.12"}, "targetRef": object{"kind": "Pod", "namespace": namespace,
		"name": text(pod, "metadata", "name"), "uid": rustFSFixtureUID(3)},
		"conditions": object{"ready": true, "serving": true, "terminating": false}}}
	return rustFSObjects{release: release, deployment: deployment, replicaSet: replicaSet,
		claim: claim, pv: pv, volume: volume, pods: []object{pod},
		attachments: []object{attachment}, endpointSlices: []object{endpointSlice}}
}
