package main

import (
	"testing"
)

func TestFleetDMCopyPlacementBindsCurrentCSIAndProviderTopology(t *testing.T) {
	const uid = "10000000-0000-0000-0000-000000000022"
	const name = "storage-worker"
	for _, tc := range []struct {
		name  string
		drift func(object, object, object, object)
	}{
		{name: "both drivers registered in the source region"},
		{name: "worker was replaced", drift: func(node, _, _, _ object) {
			valueObject(node, "metadata")["uid"] = "10000000-0000-0000-0000-000000000023"
		}},
		{name: "provider disk moved to a different region", drift: func(_, _, _, provider object) {
			valueObject(provider, "location")["name"] = "different-region"
		}},
		{name: "CSI node ID does not match the provider worker", drift: func(_, csi, _, _ object) {
			value(csi, "spec", "drivers").([]any)[0].(object)["nodeID"] = "2"
		}},
		{name: "PV does not permit the worker", drift: func(_, _, pv, _ object) {
			valueObject(pv, "spec", "nodeAffinity", "required")["nodeSelectorTerms"] = []any{}
		}},
		{name: "worker is cordoned", drift: func(node, _, _, _ object) {
			valueObject(node, "spec")["unschedulable"] = true
		}},
		{name: "Longhorn CSI is unregistered", drift: func(_, csi, _, _ object) {
			valueObject(csi, "spec")["drivers"] = value(csi, "spec", "drivers").([]any)[:1]
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := object{"apiVersion": "v1", "kind": "Node", "metadata": object{"name": name, "uid": uid, "resourceVersion": "1",
				"labels": object{"kubernetes.io/hostname": name, "csi.hetzner.cloud/location": "test-region"}},
				"spec": object{"providerID": "hcloud://1"}, "status": object{"conditions": readyConditions()}}
			csi := object{"apiVersion": "storage.k8s.io/v1", "kind": "CSINode", "metadata": object{"name": name, "uid": "10000000-0000-0000-0000-000000000024", "resourceVersion": "2",
				"ownerReferences": []any{object{"apiVersion": "v1", "kind": "Node", "name": name, "uid": uid}}},
				"spec": object{"drivers": []any{
					object{"name": hetznerCSIDriver, "nodeID": "1", "topologyKeys": []any{"csi.hetzner.cloud/location"}},
					object{"name": "driver.longhorn.io", "nodeID": name},
				}}}
			pv := object{"spec": object{"nodeAffinity": object{"required": object{"nodeSelectorTerms": []any{
				object{"matchExpressions": []any{object{"key": "csi.hetzner.cloud/location", "operator": "In", "values": []any{"test-region"}}}},
			}}}}}
			provider := object{"location": object{"name": "test-region"}}
			if tc.drift != nil {
				tc.drift(node, csi, pv, provider)
			}
			if validFleetDMCopyTopology(name, node, csi, pv, provider) != (tc.drift == nil) {
				t.Fatal("unexpected admission for the original staging placement")
			}
		})
	}
}

func TestFleetDMCopyPlacementRequiresAFreeProviderAttachment(t *testing.T) {
	csi := object{"spec": object{"drivers": []any{
		object{"name": hetznerCSIDriver, "allocatable": object{"count": float64(1)}},
	}}}
	attachment := object{"spec": object{"nodeName": "copy-worker", "attacher": hetznerCSIDriver}}
	other := object{"spec": object{"nodeName": "other-worker", "attacher": hetznerCSIDriver}}
	if !fleetDMProviderAttachmentAvailable(csi, "copy-worker", []object{other}) {
		t.Fatal("an unrelated attachment consumed the placement's capacity")
	}
	if fleetDMProviderAttachmentAvailable(csi, "copy-worker", []object{other, attachment}) {
		t.Fatal("the copy could pause the database with no provider attachment slot")
	}
	driver := value(csi, "spec", "drivers").([]any)[0].(object)
	delete(driver, "allocatable")
	if fleetDMProviderAttachmentAvailable(csi, "copy-worker", nil) {
		t.Fatal("an unknown provider attachment limit was accepted")
	}
}
