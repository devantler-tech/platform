package main

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestCorootApplicationEndpointsAllowBothAddressFamilies(t *testing.T) {
	const serviceUID = "a0000000-0000-0000-0000-000000000001"
	const podUID = "a0000000-0000-0000-0000-000000000002"
	const ns = corootApplicationNamespace
	pod := benchmarkResource{Name: "coroot-coroot-0", Namespace: ns, UID: podUID}
	service := benchmarkResource{Name: corootApplication, Namespace: ns, UID: serviceUID}
	endpointSlice := func(family, address, uid string) object {
		return object{
			"apiVersion": "discovery.k8s.io/v1", "kind": "EndpointSlice", "addressType": family,
			"metadata": object{
				"name": "coroot-" + strings.ToLower(family), "namespace": ns, "uid": serviceUID, "resourceVersion": "23",
				"labels": object{"kubernetes.io/service-name": corootApplication},
				"ownerReferences": []any{object{
					"apiVersion": "v1", "kind": "Service", "name": corootApplication, "uid": serviceUID, "controller": true,
				}},
			},
			"endpoints": []any{object{
				"addresses":  []any{address},
				"targetRef":  object{"name": pod.Name, "namespace": ns, "uid": uid, "kind": "Pod"},
				"conditions": object{"ready": true, "serving": true, "terminating": false},
			}},
		}
	}
	verify := func(ipv6UID string) bool {
		c := client{context: "admin@prod", run: func(_ context.Context, _ []byte, _ string, _ ...string) ([]byte, error) {
			return json.Marshal(object{"items": []object{
				endpointSlice("IPv4", "192.0.2.10", podUID),
				endpointSlice("IPv6", "2001:db8::10", ipv6UID),
			}})
		}}
		return verifyCorootApplicationEndpoints(t.Context(), c, service, pod)
	}
	if !verify(podUID) {
		t.Fatal("a serving pod published in both address families was refused")
	}
	if verify(serviceUID) {
		t.Fatal("a different pod UID was accepted in the second family")
	}
}

func TestCorootApplicationPeerStaysRoutableWhileOriginalDrains(t *testing.T) {
	const ns = corootApplicationNamespace
	service := benchmarkResource{Namespace: ns, Name: corootApplication, UID: "a0000000-0000-0000-0000-000000000001"}
	peer := benchmarkResource{Namespace: ns, Name: "coroot-coroot-0", UID: "a0000000-0000-0000-0000-000000000002"}
	draining := benchmarkResource{Namespace: ns, Name: "coroot-coroot-1", UID: "a0000000-0000-0000-0000-000000000003"}
	endpoint := func(pod benchmarkResource, isReady, isServing, isTerminating bool) object {
		return object{
			"addresses":  []any{"192.0.2.10"},
			"targetRef":  object{"kind": "Pod", "namespace": ns, "name": pod.Name, "uid": pod.UID},
			"conditions": object{"ready": isReady, "serving": isServing, "terminating": isTerminating},
		}
	}
	for _, trial := range []struct {
		name        string
		endpoints   []any
		wantServing bool
	}{
		{name: "both members registered, one draining", endpoints: []any{endpoint(peer, true, true, false), endpoint(draining, false, true, true)}, wantServing: true},
		{name: "only peer remains registered", endpoints: []any{endpoint(peer, true, true, false)}, wantServing: true},
		{name: "local stop has fully drained", endpoints: []any{endpoint(peer, true, true, false), endpoint(draining, false, false, true)}, wantServing: true},
		{name: "selected writer may still accept new traffic", endpoints: []any{endpoint(peer, true, true, false), endpoint(draining, true, true, false)}},
		{name: "peer unavailable", endpoints: []any{endpoint(peer, false, false, false), endpoint(draining, false, true, true)}},
		{name: "different Pod at the original name", endpoints: []any{endpoint(peer, true, true, false),
			endpoint(benchmarkResource{Namespace: ns, Name: draining.Name, UID: service.UID}, false, true, true)}},
	} {
		t.Run(trial.name, func(t *testing.T) {
			serviceSlice := object{"apiVersion": "discovery.k8s.io/v1", "kind": "EndpointSlice",
				"metadata": object{"name": "coroot-ipv4", "namespace": ns, "uid": service.UID, "resourceVersion": "1",
					"labels": object{"kubernetes.io/service-name": corootApplication},
					"ownerReferences": []any{object{
						"apiVersion": "v1", "kind": "Service", "name": service.Name, "uid": service.UID, "controller": true,
					}}},
				"endpoints": trial.endpoints}
			c := client{context: "admin@prod", run: func(_ context.Context, _ []byte, _ string, _ ...string) ([]byte, error) {
				return json.Marshal(object{"items": []object{serviceSlice}})
			}}
			if verifyCorootApplicationPeerEndpoint(t.Context(), c, service, peer, draining) != trial.wantServing {
				t.Fatal("unexpected serving endpoint qualification")
			}
		})
	}
}

func TestCorootApplicationStorageRequiresActualTenGiBProviderCapacity(t *testing.T) {
	const pvcUID = "a0000000-0000-0000-0000-000000000001"
	const pvUID = "a0000000-0000-0000-0000-000000000002"
	const namespace = "observability"
	const claimName = "data-coroot-coroot-0"
	const pvName = "pvc-" + pvcUID
	fixture := func() (object, object) {
		claim := object{
			"apiVersion": "v1", "kind": "PersistentVolumeClaim",
			"metadata": object{"name": claimName, "namespace": namespace, "uid": pvcUID, "resourceVersion": "2"},
			"spec": object{
				"volumeName": pvName, "storageClassName": "hcloud", "volumeMode": "Filesystem",
				"accessModes": []any{"ReadWriteOnce"}, "resources": object{"requests": object{"storage": "2Gi"}},
			},
			"status": object{"phase": "Bound", "capacity": object{"storage": "10Gi"}},
		}
		pv := object{
			"apiVersion": "v1", "kind": "PersistentVolume",
			"metadata": object{"name": pvName, "uid": pvUID, "resourceVersion": "3"},
			"spec": object{
				"claimRef": object{"name": claimName, "namespace": namespace, "uid": pvcUID},
				"capacity": object{"storage": "10Gi"}, "volumeMode": "Filesystem", "accessModes": []any{"ReadWriteOnce"},
				"storageClassName": "hcloud", "persistentVolumeReclaimPolicy": "Retain",
				"csi": object{"driver": "csi.hetzner.cloud", "volumeHandle": "123", "fsType": "ext4"},
			},
			"status": object{"phase": "Bound"},
		}
		return claim, pv
	}
	claim, pv := fixture()
	if source, err := validateCorootApplicationProviderClaim(claimName, claim, pv); err != nil ||
		source.RequestedBytes != 10*recoveryGiB || source.Handle != "123" || source.ClaimUID != pvcUID {
		t.Fatalf("the declared request was mistaken for physical provider capacity: %+v, %v", source, err)
	}
	for _, trial := range []struct {
		name string
		edit func(object, object)
	}{
		{"stale status", func(c, _ object) { valueObject(c, "status", "capacity")["storage"] = "2Gi" }},
		{"unsafe reclaim", func(_, p object) { valueObject(p, "spec")["persistentVolumeReclaimPolicy"] = "Delete" }},
		{"wrong claim owner", func(_, p object) { valueObject(p, "spec", "claimRef")["uid"] = pvUID }},
		{"wrong filesystem", func(_, p object) { valueObject(p, "spec", "csi")["fsType"] = "xfs" }},
		{"unknown approved size", func(c, p object) {
			valueObject(c, "status", "capacity")["storage"] = "11Gi"
			valueObject(p, "spec", "capacity")["storage"] = "11Gi"
		}},
	} {
		t.Run(trial.name, func(t *testing.T) {
			originalClaim, originalPV := fixture()
			trial.edit(originalClaim, originalPV)
			if _, err := validateCorootApplicationProviderClaim(claimName, originalClaim, originalPV); err == nil {
				t.Fatal("an unverified provider source was accepted")
			}
		})
	}
}

func TestCorootApplicationProviderAttachmentRequiresExactCSIOwner(t *testing.T) {
	source := providerVolumeClaim{Namespace: corootApplicationNamespace, Claim: "data-coroot-coroot-0", PV: "pvc-a0000000-0000-0000-0000-000000000001", Handle: "123"}
	volume := object{
		"id": float64(123), "size": float64(10), "status": "available", "linux_device": "/dev/disk/by-id/scsi-0HC_Volume_123",
		"assignee": object{"type": "server", "id": float64(55)}, "server": float64(55),
		"labels": object{"managed-by": "csi-driver", "pvc-namespace": source.Namespace, "pvc-name": source.Claim, "pv-name": source.PV},
	}
	if !corootApplicationProviderAttached(volume, source, "hcloud://55") {
		t.Fatal("the exact bound native provider volume was rejected")
	}
	volume["server"] = nil
	if !corootApplicationProviderAttached(volume, source, "hcloud://55") {
		t.Fatal("the authoritative assignee no longer works without the deprecated server field")
	}
	if corootApplicationProviderAttached(volume, source, "hcloud://56") {
		t.Fatal("an unrelated Kubernetes node was accepted")
	}
	volume["id"] = float64(124)
	if corootApplicationProviderAttached(volume, source, "hcloud://55") {
		t.Fatal("a response for another disk was accepted")
	}
	volume["id"] = float64(123)
	for _, key := range []string{"managed-by", "pvc-namespace", "pvc-name", "pv-name"} {
		labels := valueObject(volume, "labels")
		original := labels[key]
		labels[key] = "different-owner"
		if corootApplicationProviderAttached(volume, source, "hcloud://55") {
			t.Errorf("different provider label %q was accepted", key)
		}
		labels[key] = original
	}
	volume["assignee"], volume["server"] = nil, float64(55)
	if corootApplicationProviderAttached(volume, source, "hcloud://55") {
		t.Fatal("the deprecated server field replaced an unverified assignee")
	}
}

func TestCorootApplicationObserverPermitsOnlyItsFixedNativeReads(t *testing.T) {
	prefix := []string{"--context=admin@prod", "--request-timeout=20s"}
	for _, trial := range []struct {
		args []string
		want bool
	}{
		{[]string{"get", "pod", "coroot-coroot-0", "--output=json", "--namespace=observability"}, true},
		{[]string{"get", "persistentvolumeclaim", "data-coroot-coroot-1", "--output=json", "--namespace=observability"}, true},
		{[]string{"get", "volumeattachments.storage.k8s.io", "--output=json"}, true},
		{[]string{"get", "endpointslices.discovery.k8s.io", "--output=json", "--namespace=observability"}, true},
		{[]string{"get", "configmap", "longhorn-v2-coroot-app-0", "--output=json", "--namespace=longhorn-system", "--ignore-not-found"}, true},
		{[]string{"get", "configmap", "longhorn-v2-coroot-app-1", "--output=json", "--namespace=longhorn-system", "--ignore-not-found"}, true},
		{[]string{"get", "configmap", "longhorn-v2-coroot-app-2", "--output=json", "--namespace=longhorn-system", "--ignore-not-found"}, false},
		{[]string{"get", "configmap", "longhorn-v2-coroot-app-0", "--output=json", "--namespace=observability", "--ignore-not-found"}, false},
		{[]string{"get", "pods", "--output=json", "--namespace=observability"}, false},
		{[]string{"get", "pod", "coroot-coroot-0", "--output=json"}, false},
		{[]string{"get", "pod", "coroot-coroot-0", "--output=json", "--namespace=kube-system"}, false},
		{[]string{"get", "pod", "coroot-clickhouse-shard-0-0", "--output=json", "--namespace=observability"}, false},
		{[]string{"get", "secret", "coroot-coroot", "--output=json", "--namespace=observability"}, false},
		{[]string{"get", "persistentvolume", "other", "--output=json"}, false},
		{[]string{"delete", "pod", "coroot-coroot-0", "--output=json", "--namespace=observability"}, false},
	} {
		if got := corootApplicationReadAllowed("kubectl", append(slices.Clone(prefix), trial.args...)...); got != trial.want {
			t.Errorf("%v: permitted=%t, want %t", trial.args, got, trial.want)
		}
	}
}
