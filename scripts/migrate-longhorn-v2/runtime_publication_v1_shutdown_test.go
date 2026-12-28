package main

import (
	"strings"
	"testing"
)

func TestRuntimePublicationV1ShutdownIsOnlyAnExplicitSettingChange(t *testing.T) {
	const before = `spec:
  values:
    defaultSettings: {v1DataEngine: true, v2DataEngine: true}
    persistence: {defaultClass: false}
`
	after := strings.Replace(before, "v1DataEngine: true", "v1DataEngine: false", 1)
	if !runtimePublicationV1ShutdownChange([]byte(before), []byte(after)) {
		t.Fatal("the isolated Longhorn Helm setting change was not accepted")
	}
	for _, invalid := range []string{
		before,
		strings.Replace(after, "v2DataEngine: true", "v2DataEngine: false", 1),
		strings.Replace(after, "defaultClass: false", "defaultClass: true", 1),
		strings.Replace(after, "v1DataEngine: false", "v1DataEngine: 'false'", 1),
		after + "---\nkind: ConfigMap\n",
	} {
		if runtimePublicationV1ShutdownChange([]byte(before), []byte(invalid)) {
			t.Fatalf("the production change included more than the V1 setting: %s", invalid)
		}
	}
}

func TestRuntimeV1ShutdownRequiresStoppedV1StorageAndIdleV1Managers(t *testing.T) {
	native := func(kind, name, uid, engine string) object {
		return object{
			"kind": kind, "apiVersion": "longhorn.io/v1beta2",
			"metadata": object{"name": name, "namespace": "longhorn-system", "uid": uid, "resourceVersion": "1"},
			"spec":     object{"dataEngine": engine},
		}
	}
	for _, scenario := range []struct {
		name        string
		change      func(*runtimeV2OnlyStorage)
		allowV1     bool
		wantSuccess bool
	}{
		{name: "first transition", allowV1: true, wantSuccess: true},
		{name: "previous setting still on"},
		{name: "legacy manager still present after disable", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			s.v1Setting["value"] = "false"
		}},
		{name: "settled signed release", allowV1: true, wantSuccess: true, change: func(s *runtimeV2OnlyStorage) {
			s.v1Setting["value"] = "false"
			s.managers = s.managers[:1]
			s.pods = s.pods[:1]
		}},
		{name: "kept V1 original", allowV1: true, wantSuccess: true, change: runtimeShutdownTestKeptV1},
		{name: "kept V1 original after disable", allowV1: true, wantSuccess: true, change: func(s *runtimeV2OnlyStorage) {
			runtimeShutdownTestKeptV1(s)
			s.v1Setting["value"] = "false"
			s.managers, s.pods = s.managers[:1], s.pods[:1]
		}},
		{name: "attached V1 volume", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			runtimeShutdownTestKeptV1(s)
			valueObject(s.volumes[0], "status")["state"] = "attached"
		}},
		{name: "V1 volume about to attach", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			runtimeShutdownTestKeptV1(s)
			valueObject(s.volumes[0], "spec")["nodeID"] = "storage-node"
		}},
		{name: "V1 volume with a pending attachment", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			runtimeShutdownTestKeptV1(s)
			valueObject(s.volumes[0], "status")["pendingNodeID"] = "storage-node"
		}},
		{name: "V1 volume with an attachment ticket", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			runtimeShutdownTestKeptV1(s)
			valueObject(s.tickets[0], "spec")["attachmentTickets"] = object{"backup": object{"nodeID": "storage-node"}}
		}},
		{name: "V1 volume without its attachment record", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			runtimeShutdownTestKeptV1(s)
			s.tickets = []object{}
		}},
		{name: "V1 volume requested by a pod", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			runtimeShutdownTestKeptV1(s)
			s.attachments = []object{{"apiVersion": "storage.k8s.io/v1", "kind": "VolumeAttachment",
				"metadata": object{"name": "csi-request", "uid": "a0100000-0000-0000-0000-000000000015", "resourceVersion": "1"},
				"spec":     object{"source": object{"persistentVolumeName": "pvc-volume"}}}}
		}},
		{name: "unread attachment tickets", allowV1: true, change: func(s *runtimeV2OnlyStorage) { s.tickets = nil }},
		{name: "unread attachments", allowV1: true, change: func(s *runtimeV2OnlyStorage) { s.attachments = nil }},
		{name: "V1 volume waiting for a restore", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			runtimeShutdownTestKeptV1(s)
			valueObject(s.volumes[0], "status")["restoreRequired"] = true
		}},
		{name: "V1 volume without a state", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			runtimeShutdownTestKeptV1(s)
			delete(s.volumes[0], "status")
		}},
		{name: "running V1 engine", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			runtimeShutdownTestKeptV1(s)
			valueObject(s.engines[0], "status")["currentState"] = "running"
		}},
		{name: "assigned V1 engine", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			runtimeShutdownTestKeptV1(s)
			valueObject(s.engines[0], "spec")["nodeID"] = "storage-node"
		}},
		{name: "starting V1 replica", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			runtimeShutdownTestKeptV1(s)
			valueObject(s.replicas[0], "spec")["desireState"] = "running"
		}},
		{name: "V1 replica still in a manager", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			runtimeShutdownTestKeptV1(s)
			valueObject(s.replicas[0], "status")["instanceManagerName"] = "instance-manager-idle-v1"
		}},
		{name: "volume of an unknown engine", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			runtimeShutdownTestKeptV1(s)
			delete(valueObject(s.volumes[0], "spec"), "dataEngine")
		}},
		{name: "Longhorn PV without its volume", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			valueObject(s.pvs[0], "spec", "csi")["volumeHandle"] = "missing"
		}},
		{name: "PV without a driver", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			delete(valueObject(s.pvs[0], "spec", "csi"), "driver")
		}},
		{name: "claim bound to another driver than its class", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			runtimeShutdownTestBindClaim(s)
			valueObject(s.pvs[0], "spec", "csi")["driver"] = "csi.hetzner.cloud"
		}},
		{name: "retained direct CSI PV", allowV1: true, wantSuccess: true, change: func(s *runtimeV2OnlyStorage) {
			valueObject(s.pvs[0], "spec", "csi")["driver"] = "csi.hetzner.cloud"
		}},
		{name: "untyped V1 process", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			valueObject(s.managers[1], "status")["instances"] = object{"engine": object{}}
		}},
		{name: "V1 backing image", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			valueObject(s.managers[1], "status")["backingImages"] = object{"source": object{}}
		}},
		{name: "unknown V1 manager state", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			valueObject(s.managers[1], "status")["currentState"] = "unknown"
		}},
		{name: "incomplete replica inventory", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			s.replicas = nil
		}},
		{name: "orphan running V1 pod", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			s.managers = s.managers[:1]
		}},
		{name: "orphan pod under wrong name", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			valueObject(s.pods[1], "metadata")["name"] = "stray-runtime"
		}},
		{name: "replaced pod owner", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			owners := value(s.pods[0], "metadata", "ownerReferences").([]any)
			owners[0].(object)["uid"] = "a0100000-0000-0000-0000-000000000099"
		}},
		{name: "native launch does not match the engine label", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			containers := value(s.pods[0], "spec", "containers").([]any)
			containers[0].(object)["args"] = []any{"instance-manager"}
		}},
		{name: "incomplete runtime pod inventory", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			s.pods = nil
		}},
		{name: "pending direct CSI claim without a PV", allowV1: true, wantSuccess: true, change: func(s *runtimeV2OnlyStorage) {
			s.classes[0]["provisioner"] = "csi.hetzner.cloud"
		}},
		{name: "lost direct CSI claim with disappeared PV", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			s.classes[0]["provisioner"] = "csi.hetzner.cloud"
			s.claims[0]["status"] = object{"phase": "Lost"}
			valueObject(s.claims[0], "spec")["volumeName"] = "absent-provider-pv"
		}},
		{name: "unknown storage class", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			valueObject(s.claims[0], "spec")["storageClassName"] = "missing"
		}},
		{name: "pending claim on V1 Longhorn class", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			s.classes[0]["parameters"] = object{"dataEngine": "v1"}
		}},
		{name: "same claim name across separate namespaces", allowV1: true, wantSuccess: true, change: func(s *runtimeV2OnlyStorage) {
			s.claims = append(s.claims, runtimeShutdownTestPendingClaim("other", "a0100000-0000-0000-0000-000000000013"))
		}},
		{name: "claim retains its former Longhorn class after V2 binding", allowV1: true, wantSuccess: true, change: func(s *runtimeV2OnlyStorage) {
			runtimeShutdownTestBindClaim(s)
		}},
		{name: "claim binding has changed identity", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			runtimeShutdownTestBindClaim(s)
			valueObject(s.pvs[0], "spec", "claimRef")["uid"] = "a0100000-0000-0000-0000-000000000099"
		}},
		{name: "pending claim carries a provider provisioner annotation", allowV1: true, change: func(s *runtimeV2OnlyStorage) {
			valueObject(s.claims[0], "metadata")["annotations"] = object{"volume.kubernetes.io/storage-provisioner": "csi.hetzner.cloud"}
		}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			estate := runtimeV2OnlyStorage{
				v1Setting: native("Setting", "v1-data-engine", "a0100000-0000-0000-0000-000000000001", ""),
				v2Setting: native("Setting", "v2-data-engine", "a0100000-0000-0000-0000-000000000002", ""),
				volumes:   []object{native("Volume", "pvc-volume", "a0100000-0000-0000-0000-000000000003", "v2")},
				engines:   []object{native("Engine", "instance-engine", "a0100000-0000-0000-0000-000000000004", "v2")},
				replicas:  []object{native("Replica", "instance-replica", "a0100000-0000-0000-0000-000000000005", "v2")},
				managers: []object{
					native("InstanceManager", "instance-manager-v2", "a0100000-0000-0000-0000-000000000006", "v2"),
					native("InstanceManager", "instance-manager-idle-v1", "a0100000-0000-0000-0000-000000000007", "v1"),
				},
				pvs: []object{{
					"kind": "PersistentVolume", "apiVersion": "v1",
					"metadata": object{"name": "pvc-volume", "uid": "a0100000-0000-0000-0000-000000000008", "resourceVersion": "1"},
					"spec":     object{"csi": object{"driver": "driver.longhorn.io", "volumeHandle": "pvc-volume"}},
				}},
			}
			ticket := native("VolumeAttachment", "pvc-volume", "a0100000-0000-0000-0000-000000000014", "")
			ticket["spec"] = object{"volume": "pvc-volume", "attachmentTickets": object{}}
			estate.tickets, estate.attachments = []object{ticket}, []object{}
			estate.v1Setting["value"] = "true"
			estate.v2Setting["value"] = "true"
			estate.managers[1]["status"] = object{"currentState": "running"}
			estate.pods = []object{
				runtimeShutdownTestManagerPod(estate.managers[0], "start-spdk-tgt", "a0100000-0000-0000-0000-000000000009"),
				runtimeShutdownTestManagerPod(estate.managers[1], "instance-manager", "a0100000-0000-0000-0000-000000000010"),
			}
			estate.classes = []object{{
				"apiVersion": "storage.k8s.io/v1", "kind": "StorageClass", "provisioner": "driver.longhorn.io",
				"metadata":   object{"name": "new-claims", "uid": "a0100000-0000-0000-0000-000000000011", "resourceVersion": "1"},
				"parameters": object{"dataEngine": "v2"},
			}}
			estate.claims = []object{runtimeShutdownTestPendingClaim("application", "a0100000-0000-0000-0000-000000000012")}
			if scenario.change != nil {
				scenario.change(&estate)
			}
			digest, err := estate.epochWithIdleV1(scenario.allowV1)
			if (err == nil) != scenario.wantSuccess || (len(digest) == 64) != scenario.wantSuccess {
				t.Fatalf("unexpected V1 shutdown qualification: %q, %v", digest, err)
			}
		})
	}
}

func runtimeShutdownTestManagerPod(manager object, mode, uid string) object {
	const node = "storage-node"
	const image = "longhorn-instance-manager:test"
	spec := valueObject(manager, "spec")
	spec["nodeID"], spec["image"] = node, image
	engine := text(spec, "dataEngine")
	name := text(manager, "metadata", "name")
	return object{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": object{"name": name, "namespace": "longhorn-system", "uid": uid, "resourceVersion": "1",
			"labels": object{"longhorn.io/data-engine": engine, "longhorn.io/component": "instance-manager"},
			"ownerReferences": []any{object{"apiVersion": "longhorn.io/v1beta2", "kind": "InstanceManager",
				"uid": text(manager, "metadata", "uid"), "name": name, "controller": true}}},
		"spec": object{"nodeName": node, "containers": []any{object{"name": "instance-manager", "image": image,
			"args": []any{mode}, "env": []any{object{"name": "DATA_ENGINE", "value": engine}}}}},
		"status": object{"phase": "Running"},
	}
}

func runtimeShutdownTestPendingClaim(namespace, uid string) object {
	return object{
		"apiVersion": "v1", "kind": "PersistentVolumeClaim",
		"metadata": object{"name": "pending", "namespace": namespace, "uid": uid, "resourceVersion": "1"},
		"spec":     object{"storageClassName": "new-claims"}, "status": object{"phase": "Pending"},
	}
}

func runtimeShutdownTestBindClaim(storage *runtimeV2OnlyStorage) {
	claim, pv := storage.claims[0], storage.pvs[0]
	claim["status"] = object{"phase": "Bound"}
	valueObject(claim, "spec")["volumeName"] = text(pv, "metadata", "name")
	storage.classes[0]["parameters"] = object{"dataEngine": "v1"}
	valueObject(pv, "spec")["claimRef"] = object{
		"namespace": text(claim, "metadata", "namespace"),
		"name":      text(claim, "metadata", "name"),
		"uid":       text(claim, "metadata", "uid"),
	}
}

// An original kept on V1 disks: its engine and copy are stopped, and nothing attaches it.
func runtimeShutdownTestKeptV1(storage *runtimeV2OnlyStorage) {
	for _, item := range []object{storage.volumes[0], storage.engines[0], storage.replicas[0]} {
		valueObject(item, "spec")["dataEngine"] = "v1"
	}
	storage.volumes[0]["status"] = object{"state": "detached"}
	for _, item := range []object{storage.engines[0], storage.replicas[0]} {
		valueObject(item, "spec")["desireState"] = "stopped"
		item["status"] = object{"currentState": "stopped", "instanceManagerName": ""}
	}
	valueObject(storage.replicas[0], "spec")["nodeID"] = "storage-node"
}
